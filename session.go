package main

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Salvataggio e ripresa delle scansioni.

type savedItem struct {
	Item
	Runs []Run   `json:"runs,omitempty"`
	Res  []byte  `json:"res,omitempty"`
	Alt  [][]Run `json:"alt,omitempty"`
	Chk  bool    `json:"chk,omitempty"`
}

type savedSession struct {
	Version   int            `json:"version"`
	Saved     time.Time      `json:"saved"`
	Device    DeviceInfo     `json:"device"`
	Mode      string         `json:"mode"`
	Existing  bool           `json:"existing"`
	State     string         `json:"state"`
	DeepPos   int64          `json:"deepPos"`
	DeepDone  bool           `json:"deepDone"`
	Counters  map[string]int `json:"counters"`
	Parts     []Partition    `json:"parts"`
	Items     []savedItem    `json:"items"`
	NTFSRecs  []int64        `json:"ntfsRecs,omitempty"`
	FATDirs   []int64        `json:"fatDirs,omitempty"`
	ExfatSets []int64        `json:"exfatSets,omitempty"`
	Boots     []int64        `json:"boots,omitempty"`
}

type sessionInfo struct {
	File     string  `json:"file"`
	Saved    int64   `json:"saved"`
	Device   string  `json:"device"`
	Size     int64   `json:"size"`
	Mode     string  `json:"mode"`
	State    string  `json:"state"`
	Found    int     `json:"found"`
	Progress float64 `json:"progress"`
}

func sessionsDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	d := filepath.Join(base, "RecuperaFile", "Sessioni")
	os.MkdirAll(d, 0o755)
	return d
}

func saveSession(j *Job) {
	j.mu.Lock()
	if j.Device == nil || len(j.items) == 0 {
		j.mu.Unlock()
		return
	}
	s := savedSession{Version: 2, Saved: time.Now(), Device: *j.Device, Mode: j.Mode, Existing: j.opts.Existing,
		State: j.State, DeepPos: j.deepPos, DeepDone: j.deepDone, Counters: map[string]int{}, Parts: j.Parts,
		NTFSRecs: j.ntfsRecs, FATDirs: j.fatDirs, ExfatSets: j.exfatSets, Boots: j.boots}
	for k, v := range j.counters {
		s.Counters[k] = v
	}
	for _, it := range j.items {
		s.Items = append(s.Items, savedItem{Item: *it, Runs: it.runs, Res: it.resident, Alt: it.altRuns, Chk: it.checked})
	}
	if j.session == "" {
		j.session = filepath.Join(sessionsDir(), time.Now().Format("2006-01-02_15-04-05")+".rfs")
	}
	path := j.session
	j.lastSave = time.Now()
	j.mu.Unlock()
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		log.Printf("salvataggio sessione: %v", err)
		return
	}
	zw := gzip.NewWriter(f)
	err = json.NewEncoder(zw).Encode(s)
	zw.Close()
	f.Close()
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		log.Printf("salvataggio sessione: %v", err)
	}
}

func loadSession(path string) (*savedSession, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, errors.New("file di sessione non valido")
	}
	var s savedSession
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		return nil, errors.New("file di sessione danneggiato")
	}
	return &s, nil
}

func listSessions() []sessionInfo {
	var out []sessionInfo
	files, _ := filepath.Glob(filepath.Join(sessionsDir(), "*.rfs"))
	for _, f := range files {
		s, err := loadSession(f)
		if err != nil {
			continue
		}
		prog := 1.0
		if !s.DeepDone && s.Mode != "rapida" && s.Device.Size > 0 {
			prog = float64(s.DeepPos) / float64(s.Device.Size)
		}
		vis := 0
		for _, it := range s.Items {
			if !it.Hidden {
				vis++
			}
		}
		out = append(out, sessionInfo{File: f, Saved: s.Saved.UnixMilli(), Device: s.Device.Title, Size: s.Device.Size,
			Mode: s.Mode, State: s.State, Found: vis, Progress: prog})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Saved > out[b].Saved })
	return out
}

func deleteSession(path string) error {
	if filepath.Dir(path) != sessionsDir() || !strings.HasSuffix(path, ".rfs") {
		return errors.New("percorso non valido")
	}
	return os.Remove(path)
}

// matchDevice ritrova il dispositivo della sessione tra quelli collegati.
func matchDevice(want DeviceInfo) (DeviceInfo, error) {
	if want.Kind == "image" {
		if _, err := os.Stat(want.Path); err != nil {
			return want, fmt.Errorf("il file immagine %s non è più disponibile", want.Path)
		}
		return want, nil
	}
	devs := listDevices()
	for _, d := range devs {
		if d.ID == want.ID && d.Size == want.Size {
			return d, nil
		}
	}
	for _, d := range devs {
		if d.Kind == want.Kind && d.Size == want.Size && d.Model == want.Model && d.Label == want.Label {
			return d, nil
		}
	}
	return want, errors.New("il dispositivo della scansione salvata non è collegato: collegalo e riprova")
}

// openSavedSession carica i risultati di una sessione; se resume è vero e la
// scansione profonda era incompleta, la riprende da dove si era fermata.
func openSavedSession(path string, resume bool) error {
	s, err := loadSession(path)
	if err != nil {
		return err
	}
	dev, derr := matchDevice(s.Device)
	items := make([]*Item, 0, len(s.Items))
	for _, si := range s.Items {
		it := si.Item
		it.runs, it.resident, it.altRuns, it.checked = si.Runs, si.Res, si.Alt, si.Chk
		items = append(items, &it)
	}
	if resume && s.Mode != "rapida" && !s.DeepDone {
		if derr != nil {
			return derr
		}
		return startScan(dev, ScanOpts{Mode: s.Mode, Existing: s.Existing, resumeItems: items, deepPos: s.DeepPos,
			counters: s.Counters, ntfsRecs: s.NTFSRecs, fatDirs: s.FATDirs, exfatSets: s.ExfatSets, boots: s.Boots, session: path})
	}
	// solo consultazione: serve comunque il dispositivo per anteprime e recupero
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.State == "scanning" {
		return errors.New("una scansione è già in corso")
	}
	if job.disk != nil {
		job.disk.Close()
		job.disk = nil
	}
	if derr == nil {
		if raw, size, sector, err := openSource(dev); err == nil {
			job.disk = NewDisk(raw, size, sector)
		}
	}
	devCopy := dev
	job.State, job.Mode, job.Device, job.Parts, job.session = "done", s.Mode, &devCopy, s.Parts, path
	job.Message, job.Phase, job.Progress = "", "", 1
	job.deepPos, job.deepDone, job.counters = s.DeepPos, s.DeepDone, s.Counters
	job.ntfsRecs, job.fatDirs, job.exfatSets, job.boots = s.NTFSRecs, s.FATDirs, s.ExfatSets, s.Boots
	job.opts = ScanOpts{Mode: s.Mode, Existing: s.Existing}
	job.items, job.rev = nil, 0
	for _, it := range items {
		it.ID = len(job.items)
		job.rev++
		it.Rev = job.rev
		job.items = append(job.items, it)
	}
	job.Found = len(job.items)
	if !s.DeepDone && s.Mode != "rapida" {
		job.State = "cancelled"
		job.Message = "Scansione salvata incompleta: puoi riprenderla."
	}
	if derr != nil {
		job.Message = "Il dispositivo non è collegato: puoi vedere l'elenco ma non recuperare i file finché non lo ricolleghi."
	}
	return nil
}
