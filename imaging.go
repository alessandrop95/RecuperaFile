package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Copia di sicurezza di un disco in un file immagine, come ddrescue:
// prima si legge tutto ciò che è leggibile saltando le zone difficili,
// poi si ritorna sulle zone saltate settore per settore.

type imgRange struct {
	Off int64 `json:"off"`
	Len int64 `json:"len"`
}

type imageMap struct {
	Device  string     `json:"device"`
	Size    int64      `json:"size"`
	Pass    int        `json:"pass"`
	Pos     int64      `json:"pos"`
	Pending []imgRange `json:"pending"` // da rileggere
	Bad     []imgRange `json:"bad"`     // illeggibili
}

type ImageJob struct {
	mu       sync.Mutex
	State    string
	Pass     int
	Done     int64
	Total    int64
	BadBytes int64
	Speed    float64
	ETA      float64
	Dest     string
	Message  string
	Device   string
	cancel   int32
	pause    int32
	started  time.Time
}

var ijob = &ImageJob{State: "idle"}

func (j *ImageJob) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	return map[string]any{"state": j.State, "pass": j.Pass, "done": j.Done, "total": j.Total, "bad": j.BadBytes,
		"speed": j.Speed, "eta": j.ETA, "dest": j.Dest, "message": j.Message, "device": j.Device,
		"paused": atomic.LoadInt32(&j.pause) != 0}
}

func (j *ImageJob) wait() bool {
	for atomic.LoadInt32(&j.pause) != 0 && atomic.LoadInt32(&j.cancel) == 0 {
		time.Sleep(200 * time.Millisecond)
	}
	return atomic.LoadInt32(&j.cancel) != 0
}

func startImaging(dev DeviceInfo, dest string) error {
	ijob.mu.Lock()
	if ijob.State == "running" {
		ijob.mu.Unlock()
		return errors.New("una copia è già in corso")
	}
	ijob.mu.Unlock()
	if dest == "" {
		return errors.New("scegli dove salvare il file immagine")
	}
	if err := checkDestination(dest, &dev); err != nil {
		return err
	}
	raw, size, sector, err := openSource(dev)
	if err != nil {
		return err
	}
	mapPath := dest + ".mappa"
	m := &imageMap{Device: dev.ID, Size: size, Pass: 1}
	if b, err := os.ReadFile(mapPath); err == nil {
		var old imageMap
		if json.Unmarshal(b, &old) == nil && old.Size == size {
			m = &old // ripresa di una copia interrotta
		}
	}
	if m.Pass == 1 && m.Pos == 0 {
		have := int64(0)
		if st, err := os.Stat(dest); err == nil {
			have = st.Size()
		}
		if free := freeSpace(dest); free > 0 && free+have < size {
			raw.Close()
			return fmt.Errorf("spazio insufficiente: servono %s, disponibili %s", humanSize(size), humanSize(free))
		}
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		raw.Close()
		return fmt.Errorf("impossibile creare il file: %v", err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		raw.Close()
		return fmt.Errorf("impossibile preparare il file: %v", err)
	}
	ijob.mu.Lock()
	ijob.State, ijob.Pass, ijob.Done, ijob.Total, ijob.BadBytes = "running", m.Pass, m.Pos, size, 0
	ijob.Speed, ijob.ETA, ijob.Dest, ijob.Message, ijob.Device, ijob.started = 0, 0, dest, "", dev.Title, time.Now()
	atomic.StoreInt32(&ijob.cancel, 0)
	atomic.StoreInt32(&ijob.pause, 0)
	ijob.mu.Unlock()
	go func() {
		defer raw.Close()
		defer f.Close()
		err := runImaging(raw, f, m, mapPath, int64(sector))
		saveMap(mapPath, m)
		ijob.mu.Lock()
		defer ijob.mu.Unlock()
		switch {
		case err == errCancelled:
			ijob.State = "cancelled"
			ijob.Message = "Copia interrotta: avviandola di nuovo sullo stesso file riprenderà da dove si è fermata."
		case err != nil:
			ijob.State = "error"
			ijob.Message = err.Error()
		default:
			ijob.State = "done"
			if bad := sumRanges(m.Bad); bad > 0 {
				ijob.Message = fmt.Sprintf("Copia completata. %s non sono leggibili e sono stati sostituiti da zeri.", humanSize(bad))
			} else {
				ijob.Message = "Copia completata senza errori."
			}
		}
		log.Printf("copia disco: %s", ijob.State)
	}()
	return nil
}

func sumRanges(r []imgRange) int64 {
	var t int64
	for _, x := range r {
		t += x.Len
	}
	return t
}

func saveMap(path string, m *imageMap) {
	b, _ := json.Marshal(m)
	os.WriteFile(path, b, 0o644)
}

func runImaging(raw rawDevice, f *os.File, m *imageMap, mapPath string, sector int64) error {
	const chunk = int64(1 << 20)
	buf := make([]byte, chunk)
	zero := make([]byte, chunk)
	lastSave := time.Now()
	progress := func(done int64) {
		ijob.mu.Lock()
		ijob.Done = done
		ijob.Pass = m.Pass
		ijob.BadBytes = sumRanges(m.Bad) + sumRanges(m.Pending)
		el := time.Since(ijob.started).Seconds()
		if el > 2 && m.Pass == 1 {
			ijob.Speed = float64(done) / el
			if ijob.Speed > 0 {
				ijob.ETA = float64(m.Size-done) / ijob.Speed
			}
		}
		ijob.mu.Unlock()
		if time.Since(lastSave) > 10*time.Second {
			saveMap(mapPath, m)
			lastSave = time.Now()
		}
	}
	// Passaggio 1: lettura veloce, le zone con errori vengono saltate
	if m.Pass == 1 {
		skip := chunk
		for m.Pos < m.Size {
			if ijob.wait() {
				return errCancelled
			}
			n := chunk
			if m.Pos+n > m.Size {
				n = m.Size - m.Pos
			}
			rn := (n + sector - 1) / sector * sector
			got, err := raw.ReadAt(buf[:rn], m.Pos)
			if err != nil && int64(got) < n {
				// zona difficile: la si annota e si salta avanti (sempre di più)
				good := int64(got) / sector * sector
				if good > 0 {
					if _, err := f.WriteAt(buf[:good], m.Pos); err != nil {
						return fmt.Errorf("errore di scrittura: %v", err)
					}
				}
				badStart := m.Pos + good
				badLen := skip
				if badStart+badLen > m.Size {
					badLen = m.Size - badStart
				}
				m.Pending = append(m.Pending, imgRange{badStart, badLen})
				f.WriteAt(zero[:min64(badLen, chunk)], badStart)
				m.Pos = badStart + badLen
				if skip < 64*chunk {
					skip *= 2
				}
			} else {
				if _, err := f.WriteAt(buf[:n], m.Pos); err != nil {
					return fmt.Errorf("errore di scrittura: %v", err)
				}
				m.Pos += n
				skip = chunk
			}
			progress(m.Pos)
		}
		m.Pass, m.Pos = 2, 0
		saveMap(mapPath, m)
	}
	// Passaggi 2 e 3: rilettura delle zone saltate, settore per settore
	sb := make([]byte, sector)
	zs := make([]byte, sector)
	for m.Pass <= 3 {
		sort.Slice(m.Pending, func(a, b int) bool { return m.Pending[a].Off < m.Pending[b].Off })
		var still []imgRange
		for idx, r := range m.Pending {
			for off := r.Off; off < r.Off+r.Len; off += sector {
				if ijob.wait() {
					m.Pending = append(still, m.Pending[idx:]...)
					return errCancelled
				}
				if _, err := raw.ReadAt(sb, off); err != nil {
					still = appendRange(still, off, sector)
					f.WriteAt(zs, off)
					continue
				}
				if _, err := f.WriteAt(sb, off); err != nil {
					return fmt.Errorf("errore di scrittura: %v", err)
				}
			}
			progress(m.Size)
		}
		m.Pending = still
		m.Pass++
		saveMap(mapPath, m)
		if len(m.Pending) == 0 {
			break
		}
	}
	m.Bad = append(m.Bad, m.Pending...)
	m.Pending = nil
	return f.Sync()
}

func appendRange(r []imgRange, off, n int64) []imgRange {
	if k := len(r); k > 0 && r[k-1].Off+r[k-1].Len == off {
		r[k-1].Len += n
		return r
	}
	return append(r, imgRange{off, n})
}
