package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errCancelled = errors.New("annullato")

type DeviceInfo struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // volume | disk | image | shadow
	Title       string `json:"title"`
	Letter      string `json:"letter,omitempty"`
	Size        int64  `json:"size"`
	FS          string `json:"fs,omitempty"`
	Label       string `json:"label,omitempty"`
	Bus         string `json:"bus,omitempty"`
	Model       string `json:"model,omitempty"`
	SSD         bool   `json:"ssd"`
	Trim        bool   `json:"trim"`
	Removable   bool   `json:"removable"`
	System      bool   `json:"system"`
	DiskNumbers []int  `json:"disks,omitempty"`
	Free        int64  `json:"free,omitempty"`
	Health      string `json:"health,omitempty"` // ok | attenzione | guasto
	HealthNote  string `json:"healthNote,omitempty"`
	Created     int64  `json:"created,omitempty"` // copie shadow
	Path        string `json:"path,omitempty"`
}

// ScanOpts: opzioni di una scansione (anche per la ripresa).
type ScanOpts struct {
	Mode     string
	Existing bool
	// ripresa da una sessione salvata
	resumeItems []*Item
	deepPos     int64
	counters    map[string]int
	ntfsRecs    []int64
	fatDirs     []int64
	exfatSets   []int64
	boots       []int64
	session     string
}

type Job struct {
	mu         sync.Mutex
	State      string // idle | scanning | done | cancelled | error
	Phase      string
	Progress   float64
	BytesDone  int64
	BytesTotal int64
	Speed      float64
	ETA        float64
	Elapsed    float64
	BadSectors int64
	Message    string
	Found      int
	Mode       string
	Device     *DeviceInfo
	Parts      []Partition

	started   time.Time
	deepStart time.Time
	pausedFor time.Duration
	items     []*Item
	rev       int64
	cancel    int32
	pause     int32
	disk      *Disk
	opts      ScanOpts
	// stato per la ripresa
	deepPos    int64
	deepDone   bool
	counters   map[string]int
	ntfsRecs   []int64
	fatDirs    []int64
	exfatSets  []int64
	boots      []int64
	session    string
	lastSave   time.Time
	repairUsed time.Duration // tempo totale dedicato alla ricomposizione dei frammenti
}

var job = &Job{State: "idle"}

// cancelled controlla l'annullamento e attende finché la scansione è in pausa.
func (j *Job) cancelled() bool {
	if atomic.LoadInt32(&j.pause) != 0 {
		t0 := time.Now()
		for atomic.LoadInt32(&j.pause) != 0 && atomic.LoadInt32(&j.cancel) == 0 {
			time.Sleep(200 * time.Millisecond)
		}
		j.mu.Lock()
		j.pausedFor += time.Since(t0)
		j.mu.Unlock()
	}
	return atomic.LoadInt32(&j.cancel) != 0
}

func (j *Job) setPhase(p string) {
	j.mu.Lock()
	j.Phase = p
	j.mu.Unlock()
}

func (j *Job) addItem(it *Item) {
	j.mu.Lock()
	it.ID = len(j.items)
	j.rev++
	it.Rev = j.rev
	j.items = append(j.items, it)
	j.Found = len(j.items)
	j.mu.Unlock()
}

// touch segnala all'interfaccia che un file è stato aggiornato.
func (j *Job) touch(it *Item) {
	j.mu.Lock()
	j.rev++
	it.Rev = j.rev
	j.mu.Unlock()
}

func (j *Job) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.started.IsZero() && j.State == "scanning" {
		j.Elapsed = (time.Since(j.started) - j.pausedFor).Seconds()
	}
	if j.disk != nil {
		j.BadSectors = atomic.LoadInt64(&j.disk.BadSectors)
	}
	visible := 0
	for _, it := range j.items {
		if !it.Hidden {
			visible++
		}
	}
	return map[string]any{
		"state": j.State, "phase": j.Phase, "progress": j.Progress, "bytesDone": j.BytesDone,
		"bytesTotal": j.BytesTotal, "speed": j.Speed, "eta": j.ETA, "elapsed": j.Elapsed,
		"badSectors": j.BadSectors, "message": j.Message, "found": visible, "mode": j.Mode,
		"device": j.Device, "parts": j.Parts, "paused": atomic.LoadInt32(&j.pause) != 0,
		"rev": j.rev, "resumable": j.State != "scanning" && j.Mode != "rapida" && !j.deepDone && j.deepPos > 0,
		"session": j.session,
	}
}

func (j *Job) itemsSince(rev int64) []*Item {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := []*Item{}
	for _, it := range j.items {
		if it.Rev > rev {
			out = append(out, it)
		}
	}
	return out
}

func (j *Job) item(id int) *Item {
	j.mu.Lock()
	defer j.mu.Unlock()
	if id < 0 || id >= len(j.items) {
		return nil
	}
	return j.items[id]
}

func (j *Job) allItems() []*Item {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]*Item(nil), j.items...)
}

func openSource(dev DeviceInfo) (rawDevice, int64, int, error) {
	if dev.Kind == "image" {
		d, err := openImage(dev.Path)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("impossibile aprire il file immagine: %v", err)
		}
		return d, d.size, 512, nil
	}
	return openDevice(dev)
}

// startScan avvia (o riprende) la scansione in background.
func startScan(dev DeviceInfo, opts ScanOpts) error {
	job.mu.Lock()
	if job.State == "scanning" {
		job.mu.Unlock()
		return errors.New("una scansione è già in corso")
	}
	if job.disk != nil {
		job.disk.Close()
		job.disk = nil
	}
	raw, size, sector, err := openSource(dev)
	if err != nil {
		job.mu.Unlock()
		return err
	}
	d := NewDisk(raw, size, sector)
	devCopy := dev
	job.State, job.Phase, job.Progress, job.BytesDone, job.BytesTotal = "scanning", "", 0, 0, size
	job.Speed, job.ETA, job.Elapsed, job.BadSectors, job.Message, job.Found = 0, 0, 0, 0, "", 0
	job.Mode, job.Device, job.Parts, job.started, job.disk = opts.Mode, &devCopy, nil, time.Now(), d
	job.items, job.rev, job.pausedFor, job.opts = nil, 0, 0, opts
	job.deepPos, job.deepDone, job.counters = opts.deepPos, false, opts.counters
	job.ntfsRecs, job.fatDirs, job.exfatSets, job.boots = opts.ntfsRecs, opts.fatDirs, opts.exfatSets, opts.boots
	job.session = opts.session
	if job.counters == nil {
		job.counters = map[string]int{}
	}
	atomic.StoreInt32(&job.cancel, 0)
	atomic.StoreInt32(&job.pause, 0)
	job.mu.Unlock()
	for _, it := range opts.resumeItems {
		job.addItem(it)
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("errore durante la scansione: %v", r)
				job.mu.Lock()
				job.State = "error"
				job.Message = fmt.Sprintf("Errore imprevisto durante la scansione: %v", r)
				job.mu.Unlock()
			}
			saveSession(job)
		}()
		err := runScan(job, d, dev, opts)
		job.mu.Lock()
		defer job.mu.Unlock()
		job.Elapsed = (time.Since(job.started) - job.pausedFor).Seconds()
		switch {
		case err == errCancelled:
			job.State = "cancelled"
			job.Message = "Scansione interrotta. Puoi recuperare i file trovati finora oppure riprenderla in seguito."
		case err != nil:
			job.State = "error"
			job.Message = err.Error()
		default:
			job.State = "done"
			job.Progress = 1
			job.ETA = 0
		}
		log.Printf("scansione terminata: %s, %d file", job.State, len(job.items))
	}()
	return nil
}

type allocRange struct {
	off, size int64
	fn        Allocator
	cs        int64
}

func scanFS(j *Job, d *Disk, p Partition, existing bool, emit func(*Item), progress func(int64, int64)) (*ScanCtx, Allocator, error) {
	ctx := &ScanCtx{d: d, part: p, includeExisting: existing, cancelled: j.cancelled, phase: j.setPhase, progress: progress, emit: emit}
	var alloc Allocator
	var err error
	switch p.FS {
	case "NTFS":
		alloc, err = ntfsScan(ctx)
	case "exFAT":
		alloc, err = exfatScan(ctx)
	case "ext2", "ext3", "ext4":
		alloc, err = extScan(ctx)
	case "HFS+":
		alloc, err = hfsScan(ctx)
	default:
		alloc, err = fatScan(ctx)
	}
	return ctx, alloc, err
}

func runScan(j *Job, d *Disk, dev DeviceInfo, opts ScanOpts) error {
	mode := opts.Mode
	resuming := len(opts.resumeItems) > 0
	doFS := (mode == "rapida" || mode == "completa") && !resuming
	doDeep := mode == "profonda" || mode == "completa"
	fsShare, deepShare := 0.85, 0.0
	if doDeep {
		fsShare, deepShare = 0.05, 0.80
	}
	setProg := func(f float64) {
		j.mu.Lock()
		j.Progress = f
		j.mu.Unlock()
	}

	j.setPhase("Lettura delle partizioni…")
	parts := findPartitions(d, dev.Kind == "volume" || dev.Kind == "shadow")
	j.mu.Lock()
	j.Parts = parts
	j.mu.Unlock()

	var allocs []allocRange
	var geoNTFS []ntfsGeom
	var geoFAT []fatGeom
	var geoExfat []exfatGeom
	namedStarts := map[int64]bool{}
	for _, it := range opts.resumeItems {
		if it.Source != "Profonda" {
			if s := it.firstOffset(); s >= 0 {
				namedStarts[s] = true
			}
		}
	}
	emitNamed := func(it *Item) {
		if s := it.firstOffset(); s >= 0 {
			if namedStarts[s] {
				return
			}
			namedStarts[s] = true
		}
		j.addItem(it)
	}

	// Fase 1: file system (in modalità profonda serve per le mappe di allocazione)
	for pi, p := range parts {
		if j.cancelled() {
			return errCancelled
		}
		if p.FS == "" {
			continue
		}
		label := fmt.Sprintf("Analisi del file system %s", p.FS)
		if len(parts) > 1 {
			label += fmt.Sprintf(" (partizione %d di %d)", pi+1, len(parts))
		}
		j.setPhase(label + "…")
		base := float64(pi) / float64(len(parts))
		emit := func(it *Item) {
			if doFS {
				emitNamed(it)
			}
		}
		ctx, alloc, err := scanFS(j, d, p, opts.Existing && doFS, emit, func(done, total int64) {
			f := 0.0
			if total > 0 {
				f = float64(done) / float64(total)
			}
			setProg((base + f/float64(len(parts))) * fsShare)
		})
		if err == errCancelled {
			return err
		}
		if err != nil {
			log.Printf("file system %s: %v", p.FS, err)
			continue
		}
		if alloc != nil && !opts.Existing {
			allocs = append(allocs, allocRange{p.Offset, p.Size, alloc, ctx.clusterSize})
		}
		if ctx.ntfsGeo != nil {
			geoNTFS = append(geoNTFS, *ctx.ntfsGeo)
		}
		if ctx.fatGeo != nil {
			geoFAT = append(geoFAT, *ctx.fatGeo)
		}
		if ctx.exfatGeo != nil {
			geoExfat = append(geoExfat, *ctx.exfatGeo)
		}
	}
	if dev.Kind == "shadow" {
		if err := compareWithLive(j, dev); err != nil {
			return err
		}
	}
	// Ricerca rapida delle partizioni perse (solo dischi interi)
	if dev.Kind != "volume" && dev.Kind != "shadow" && !resuming {
		j.setPhase("Ricerca di partizioni perse…")
		for _, off := range probeLostPartitions(d, parts, j.cancelled) {
			j.boots = append(j.boots, off)
		}
	}
	setProg(fsShare)

	// Fase 2: scansione profonda
	if doDeep {
		if err := deepScan(j, d, allocs, namedStarts, fsShare, deepShare); err != nil {
			return err
		}
		j.mu.Lock()
		j.deepDone = true
		j.mu.Unlock()
	}

	// Fase 3: partizioni perse
	lost := lostPartitions(d, parts, j.boots)
	for li, p := range lost {
		if j.cancelled() {
			return errCancelled
		}
		p.Index = len(parts) + li + 1
		p.Lost = true
		j.mu.Lock()
		j.Parts = append(j.Parts, p)
		j.mu.Unlock()
		j.setPhase(fmt.Sprintf("Analisi della partizione ritrovata %d (%s)…", li+1, p.FS))
		ctx, _, err := scanFS(j, d, p, true, func(it *Item) {
			it.Note = joinNote(it.Note, "partizione persa ritrovata")
			if it.Status == StIntegro {
				it.Status = StVerificare
			}
			emitNamed(it)
		}, func(int64, int64) {})
		if err != nil {
			continue
		}
		if ctx.ntfsGeo != nil {
			geoNTFS = append(geoNTFS, *ctx.ntfsGeo)
		}
		if ctx.fatGeo != nil {
			geoFAT = append(geoFAT, *ctx.fatGeo)
		}
		if ctx.exfatGeo != nil {
			geoExfat = append(geoExfat, *ctx.exfatGeo)
		}
	}

	// Fase 4: nomi e cartelle da strutture precedenti (dopo una formattazione)
	if doDeep {
		j.setPhase("Ricostruzione di nomi e cartelle…")
		resolveOrphans(j, d, parts, geoNTFS, geoFAT, geoExfat, emitNamed)
	}
	hideCarvedDuplicates(j)

	// Fase 5: verifica dell'integrità dei file con nome
	if err := verifyAll(j, d, fsShare+deepShare); err != nil {
		return err
	}
	markDuplicates(j, d)
	return nil
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + " · " + b
}

func deepScan(j *Job, d *Disk, allocs []allocRange, namedStarts map[int64]bool, base, share float64) error {
	j.setPhase("Scansione profonda: ricerca di foto, video e documenti…")
	j.mu.Lock()
	j.deepStart = time.Now()
	j.pausedFor = 0
	startPos := j.deepPos / blockSize * blockSize
	j.mu.Unlock()
	ss := int64(512)
	next := startPos
	findAlloc := func(abs int64) *allocRange {
		for i := range allocs {
			if abs >= allocs[i].off && abs < allocs[i].off+allocs[i].size {
				return &allocs[i]
			}
		}
		return nil
	}
	isAllocated := func(abs int64) bool {
		if a := findAlloc(abs); a != nil {
			used, known := a.fn(abs)
			return known && used
		}
		return false
	}
	isFree := func(abs int64) bool { return !isAllocated(abs) }
	lastUpdate := time.Now()
	nblocks := (d.Size + blockSize - 1) / blockSize
	for bi := startPos / blockSize; bi < nblocks; bi++ {
		if j.cancelled() {
			return errCancelled
		}
		bstart := bi * blockSize
		blk := d.block(bi)
		for s := int64(0); s < int64(len(blk)); s += ss {
			abs := bstart + s
			var head []byte
			if s+512 <= int64(len(blk)) {
				head = blk[s : s+512]
			} else {
				head = d.bytes(abs, 512)
			}
			if isAllocated(abs) {
				continue
			}
			// strutture di file system (per nomi dopo formattazione e partizioni perse)
			checkStructures(j, d, abs, head)
			if abs < next || !quickSig(head) {
				continue
			}
			hit := carveAt(d, abs, head)
			if hit == nil || hit.size <= 0 {
				continue
			}
			it := &Item{Ext: hit.ext, Cat: hit.cat, Size: hit.size, Source: "Profonda", Deleted: true,
				runs: []Run{{Off: abs, Len: hit.size}}, Camera: hit.camera}
			it.setTime(hit.mtime)
			skip := hit.confident
			switch {
			case hit.ext == "jpg":
				gran := int64(4096)
				if a := findAlloc(abs); a != nil && a.cs >= 512 {
					gran = a.cs
				}
				trunc := int64(0)
				if hit.truncated {
					trunc = hit.size
				}
				lim := d.Size - abs
				if lim > 80<<20 {
					lim = 80 << 20
				}
				budget := 8 * time.Second
				if j.repairUsed > 20*time.Minute {
					budget = 0 // tempo massimo esaurito: solo verifica
				}
				t0 := time.Now()
				segs, ok := repairJPEG(d, d.Size, abs, lim, trunc, gran, isFree, budget)
				j.repairUsed += time.Since(t0)
				if ok {
					it.runs = segs
					it.Size = 0
					for _, sg := range segs {
						it.Size += sg.Len
					}
					it.Status = StOttimo
					if len(segs) > 1 {
						it.Fragments = len(segs)
						it.Note = fmt.Sprintf("ricostruita da %d frammenti", len(segs))
						skip = false
					}
				} else {
					res := checkJPEG(d, it.runs)
					skip = false
					if res.structure && res.frac >= 0.01 {
						it.Status = StParziale
						it.Note = fmt.Sprintf("immagine leggibile circa al %d%%", int(res.frac*100))
					} else {
						it.Status = StSovrascritto
						it.Note = "dati dell'immagine non validi"
					}
				}
			default:
				cr := checkData(newItemReader(d, it), it.Size, hit.ext)
				switch {
				case cr.status != "":
					it.Status, it.Note = cr.status, cr.note
				case hit.truncated:
					it.Status, it.Note = StParziale, "file incompleto o frammentato"
				case hit.verified:
					it.Status = StOttimo
				default:
					it.Status = StVerificare
				}
				if hit.truncated {
					skip = false
				}
			}
			it.checked = true
			if skip {
				next = abs + (it.Size+ss-1)/ss*ss
			}
			if namedStarts[abs] {
				continue // già trovato con il nome originale
			}
			j.mu.Lock()
			j.counters[hit.cat]++
			n := j.counters[hit.cat]
			j.mu.Unlock()
			prefix := map[string]string{CatFoto: "Foto", CatVideo: "Video", CatDocumenti: "Documento", CatAltro: "File"}[hit.cat]
			if it.Modified != 0 {
				it.Name = fmt.Sprintf("%s_%s.%s", prefix, time.UnixMilli(it.Modified).Format("2006-01-02_15-04-05"), it.Ext)
			} else {
				it.Name = fmt.Sprintf("%s_%05d.%s", prefix, n, it.Ext)
			}
			j.addItem(it)
		}
		done := bstart + int64(len(blk))
		j.mu.Lock()
		j.deepPos = done
		j.mu.Unlock()
		if time.Since(lastUpdate) > 300*time.Millisecond || bi == nblocks-1 {
			lastUpdate = time.Now()
			j.mu.Lock()
			j.BytesDone = done
			f := float64(done) / float64(d.Size)
			j.Progress = base + share*f
			el := (time.Since(j.deepStart) - j.pausedFor).Seconds()
			if el > 1 {
				j.Speed = float64(done-startPos) / el
				if j.Speed > 0 {
					j.ETA = float64(d.Size-done) / j.Speed
				}
			}
			autosave := time.Since(j.lastSave) > time.Minute
			j.mu.Unlock()
			if autosave {
				saveSession(j)
			}
		}
	}
	return nil
}

// checkStructures annota record MFT, directory FAT/exFAT e settori di avvio
// presenti nello spazio libero.
func checkStructures(j *Job, d *Disk, abs int64, head []byte) {
	switch {
	case head[0] == 'F' && head[1] == 'I' && head[2] == 'L' && head[3] == 'E':
		u := le16(head, 4)
		if u >= 0x28 && u < 0x100 {
			j.mu.Lock()
			j.ntfsRecs = append(j.ntfsRecs, abs)
			j.mu.Unlock()
		}
	case head[0] == '.' && isFATDirStart(head):
		j.mu.Lock()
		j.fatDirs = append(j.fatDirs, abs)
		j.mu.Unlock()
	}
	if head[510] == 0x55 && head[511] == 0xAA && detectFSAt(head) != "" {
		j.mu.Lock()
		j.boots = append(j.boots, abs)
		j.mu.Unlock()
	}
	// voci exFAT (ogni 32 byte)
	for o := 0; o+96 <= len(head); o += 32 {
		if head[o] != 0x85 && head[o] != 0x05 {
			continue
		}
		if (head[o+32] == 0xC0 || head[o+32] == 0x40) && (head[o+64] == 0xC1 || head[o+64] == 0x41) {
			b := head[o:]
			if int(head[o+1]+1)*32 > len(b) {
				b = d.bytes(abs+int64(o), 19*32)
			}
			if parseExfatSet(b, abs+int64(o)) != nil {
				j.mu.Lock()
				j.exfatSets = append(j.exfatSets, abs+int64(o))
				j.mu.Unlock()
			}
		}
	}
}

func resolveOrphans(j *Job, d *Disk, parts []Partition, gN []ntfsGeom, gF []fatGeom, gE []exfatGeom, emit func(*Item)) {
	j.mu.Lock()
	nr, fd, es := j.ntfsRecs, j.fatDirs, j.exfatSets
	j.mu.Unlock()
	if len(nr) > 0 {
		var recs []*orphanRec
		for _, abs := range nr {
			if r := parseOrphanRecord(d.bytes(abs, 4096), abs); r != nil {
				recs = append(recs, r)
			}
		}
		// geometrie: volumi attuali, partizioni e cluster tipici
		geoms := append([]ntfsGeom(nil), gN...)
		for _, p := range parts {
			for _, cs := range []int64{4096, 8192, 16384, 32768, 65536, 2048, 1024, 512} {
				geoms = append(geoms, ntfsGeom{p.Offset, cs})
			}
		}
		if len(parts) == 0 {
			for _, cs := range []int64{4096, 8192, 65536} {
				geoms = append(geoms, ntfsGeom{0, cs})
			}
		}
		n := resolveOrphanNTFS(d, recs, geoms, emit)
		log.Printf("record MFT orfani: %d trovati, %d file", len(recs), n)
	}
	if len(fd) > 0 {
		var dirs []*fatOrphanDir
		for _, abs := range fd {
			if od := parseFATOrphan(d, abs); od != nil {
				dirs = append(dirs, od)
			}
		}
		n := resolveOrphanFAT(d, dirs, gF, emit)
		log.Printf("directory FAT orfane: %d, %d file", len(dirs), n)
	}
	if len(es) > 0 && len(gE) > 0 {
		var sets []*exfatOrphan
		for _, abs := range es {
			if s := parseExfatSet(d.bytes(abs, 19*32), abs); s != nil {
				sets = append(sets, s)
			}
		}
		n := 0
		for _, g := range gE {
			n += resolveOrphanExFAT(d, sets, g, emit)
		}
		log.Printf("voci exFAT orfane: %d, %d file", len(sets), n)
	}
}

// hideCarvedDuplicates nasconde i file della scansione profonda già trovati
// con il nome originale.
func hideCarvedDuplicates(j *Job) {
	items := j.allItems()
	named := map[int64]bool{}
	for _, it := range items {
		if it.Source != "Profonda" {
			if s := it.firstOffset(); s >= 0 {
				named[s] = true
			}
		}
	}
	for _, it := range items {
		if it.Source == "Profonda" && !it.Hidden && named[it.firstOffset()] {
			it.Hidden = true
			j.touch(it)
		}
	}
}

// verifyAll controlla il contenuto dei file trovati tramite file system.
func verifyAll(j *Job, d *Disk, base float64) error {
	var todo []*Item
	for _, it := range j.allItems() {
		if it.checked || it.Hidden || it.Status == StIntegro || it.Status == StSovrascritto || !checkableExt[it.Ext] {
			continue
		}
		todo = append(todo, it)
	}
	if len(todo) == 0 {
		return nil
	}
	sort.Slice(todo, func(a, b int) bool { return todo[a].firstOffset() < todo[b].firstOffset() })
	for i, it := range todo {
		if j.cancelled() {
			return errCancelled
		}
		if i%10 == 0 {
			j.mu.Lock()
			j.Phase = fmt.Sprintf("Verifica dei file trovati (%d di %d)…", i+1, len(todo))
			j.Progress = base + (1-base)*float64(i)/float64(len(todo))
			j.mu.Unlock()
		}
		verifyItem(d, it)
		j.touch(it)
	}
	return nil
}

func verifyItem(d *Disk, it *Item) {
	it.checked = true
	if it.Size > 4<<30 {
		return
	}
	cr := checkData(newItemReader(d, it), it.Size, it.Ext)
	if cr.status != StOttimo {
		for _, alt := range it.altRuns {
			c2 := checkData(newItemReader(d, &Item{Size: it.Size, runs: alt}), it.Size, it.Ext)
			if c2.status == StOttimo {
				it.runs, cr = alt, c2
				cr.note = "recuperato saltando i cluster occupati"
				break
			}
		}
	}
	if cr.status != "" {
		// il controllo del contenuto è più affidabile della mappa dei cluster
		if !(it.Status == StOttimo && cr.status == StOttimo) || it.Note == "" {
			it.Note = joinNote(it.Note, cr.note)
		}
		it.Status = cr.status
	}
	if isJPEGExt(it.Ext) && it.Camera == "" {
		ei := jpegExif(newItemReader(d, it))
		it.Camera = cameraName(ei.make, ei.model)
	}
}

// markDuplicates individua i file con contenuto identico.
func markDuplicates(j *Job, d *Disk) {
	items := j.allItems()
	bySize := map[int64][]*Item{}
	for _, it := range items {
		if !it.Hidden && it.Size > 0 {
			bySize[it.Size] = append(bySize[it.Size], it)
		}
	}
	group := 0
	for _, list := range bySize {
		if len(list) < 2 {
			continue
		}
		byHash := map[string][]*Item{}
		for _, it := range list {
			h := quickHash(d, it)
			byHash[h] = append(byHash[h], it)
		}
		for _, g := range byHash {
			if len(g) < 2 {
				continue
			}
			group++
			for _, it := range g {
				it.Dup = group
				j.touch(it)
			}
		}
	}
}

func quickHash(d *Disk, it *Item) string {
	r := newItemReader(d, it)
	h := sha1.New()
	n := int64(64 << 10)
	if n > it.Size {
		n = it.Size
	}
	b := make([]byte, n)
	r.ReadAt(b, 0)
	h.Write(b)
	if it.Size > n {
		r.ReadAt(b, it.Size-n)
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// quickSig scarta rapidamente i settori che non iniziano con una firma nota.
func quickSig(h []byte) bool {
	switch h[0] {
	case 0xFF:
		return h[1] == 0xD8 && h[2] == 0xFF
	case 0x89:
		return h[1] == 'P' && h[2] == 'N' && h[3] == 'G'
	case 'G':
		return (h[1] == 'I' && h[2] == 'F' && h[3] == '8') || quickSig2(h)
	case 'R':
		return (h[1] == 'I' && h[2] == 'F' && h[3] == 'F') || quickSig2(h)
	case '%':
		return h[1] == 'P' && h[2] == 'D' && h[3] == 'F'
	case 'P':
		return h[1] == 'K' && h[2] == 3 && h[3] == 4
	case 0xD0:
		return h[1] == 0xCF && h[2] == 0x11 && h[3] == 0xE0
	case 0x30:
		return h[1] == 0x26 && h[2] == 0xB2 && h[3] == 0x75
	case 0x1A:
		return h[1] == 0x45 && h[2] == 0xDF && h[3] == 0xA3
	case 'I':
		return (h[1] == 'I' && (h[2] == '*' || h[2] == 'R' || h[2] == 'U')) || quickSig2(h)
	case 'M':
		return h[1] == 'M' && h[2] == 0 && h[3] == '*'
	case 'B':
		return h[1] == 'M'
	}
	if len(h) < 8 {
		return false
	}
	t := string(h[4:8])
	return t == "ftyp" || t == "moov" || t == "wide" || t == "mdat" || quickSig2(h)
}

// probeLostPartitions cerca settori di avvio nelle zone non coperte dalle
// partizioni, nelle posizioni in cui di solito iniziano.
func probeLostPartitions(d *Disk, parts []Partition, cancelled func() bool) []int64 {
	covered := func(off int64) bool {
		for _, p := range parts {
			if off >= p.Offset && off < p.Offset+p.Size {
				return true
			}
		}
		return false
	}
	var cands []int64
	for _, s := range []int64{63, 128, 2048, 4096, 8192, 16384, 32768, 65536} {
		cands = append(cands, s*512)
	}
	step := int64(1 << 20)
	probes := 0
	for off := int64(0); off < d.Size && probes < 4000; off += step {
		if !covered(off) {
			cands = append(cands, off)
			probes++
		}
	}
	var found []int64
	seen := map[int64]bool{}
	for i, off := range cands {
		if i%200 == 0 && cancelled() {
			break
		}
		if seen[off] || covered(off) || off >= d.Size {
			continue
		}
		seen[off] = true
		b := d.bytes(off, 512)
		if b[510] == 0x55 && b[511] == 0xAA && detectFSAt(b) != "" {
			found = append(found, off)
		}
	}
	return found
}

// lostPartitions trasforma i settori di avvio trovati in partizioni da analizzare.
func lostPartitions(d *Disk, parts []Partition, boots []int64) []Partition {
	known := func(off int64) bool {
		for _, p := range parts {
			if off >= p.Offset && off < p.Offset+p.Size {
				return true
			}
		}
		return false
	}
	var out []Partition
	have := map[int64]bool{}
	for _, b := range boots {
		bs := d.bytes(b, 512)
		fs := detectFSAt(bs)
		var start, size int64
		switch fs {
		case "NTFS":
			bps := int64(le16(bs, 0x0B))
			spc := int64(bs[0x0D])
			if spc > 0x80 {
				spc = 1 << (256 - spc)
			}
			total := int64(le64(bs, 0x28)) * bps
			mft := int64(le64(bs, 0x30)) * bps * spc
			// settore principale oppure copia di riserva alla fine del volume
			for _, st := range []int64{b, b - total} {
				if st >= 0 && st+mft < d.Size && bytes.HasPrefix(d.bytes(st+mft, 4), []byte("FILE")) {
					start, size = st, total+bps
					break
				}
			}
		case "exFAT":
			bps := int64(1) << bs[108]
			start, size = b, int64(le64(bs, 72))*bps
			if b >= 12*bps && bytes.Equal(d.bytes(b-12*bps, 512)[3:11], []byte("EXFAT   ")) {
				continue // copia di riserva (settore 12)
			}
		default:
			bps := int64(le16(bs, 11))
			tot := int64(le16(bs, 19))
			if tot == 0 {
				tot = int64(le32(bs, 32))
			}
			start, size = b, tot*bps
			if b >= 6*bps && isFATBoot(d.bytes(b-6*bps, 512)) {
				continue // copia di riserva FAT32 (settore 6)
			}
		}
		if size <= 0 || start < 0 || known(start) || have[start] {
			continue
		}
		if start+size > d.Size {
			size = d.Size - start
		}
		have[start] = true
		p := detectPartition(d, start, size)
		if p.FS == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// usato da altre parti del programma
func countByCat(items []*Item) map[string]int {
	m := map[string]int{}
	for _, it := range items {
		m[it.Cat]++
	}
	return m
}

// compareWithLive confronta i file di una copia shadow con quelli attuali:
// mostra solo quelli non più presenti o diversi.
func compareWithLive(j *Job, dev DeviceInfo) error {
	if dev.Letter == "" {
		return nil
	}
	j.setPhase("Confronto con i file attuali di " + dev.Letter + "…")
	raw, size, sector, err := openDevice(DeviceInfo{Kind: "volume", Path: `\\.\` + dev.Letter, Letter: dev.Letter})
	if err != nil {
		return nil
	}
	ld := NewDisk(raw, size, sector)
	defer ld.Close()
	type info struct {
		size  int64
		mtime int64
	}
	live := map[string]info{}
	p := detectPartition(ld, 0, size)
	if p.FS != "NTFS" {
		return nil
	}
	ctx := &ScanCtx{d: ld, part: p, includeExisting: true, cancelled: j.cancelled, phase: j.setPhase,
		progress: func(int64, int64) {}, emit: func(it *Item) {
			if it.Status == StIntegro {
				live[strings.ToLower(it.Dir+"\\"+it.Name)] = info{it.Size, it.Modified}
			}
		}}
	if _, err := ntfsScan(ctx); err == errCancelled {
		return err
	}
	for _, it := range j.allItems() {
		if it.Status != StIntegro {
			continue
		}
		cur, ok := live[strings.ToLower(it.Dir+"\\"+it.Name)]
		switch {
		case !ok:
			it.Status, it.Note = StOttimo, "non più presente sul disco attuale"
		case cur.size == it.Size && (cur.mtime == it.Modified || it.Modified == 0):
			it.Hidden = true // identico al file attuale
		default:
			it.Status, it.Note = StOttimo, "versione precedente (il file attuale è diverso)"
		}
		j.touch(it)
	}
	return nil
}
