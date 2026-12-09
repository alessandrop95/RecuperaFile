package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

// Ricostruzione di nomi e cartelle da strutture rimaste sul disco dopo una
// formattazione: record MFT di NTFS, directory FAT ed exFAT "orfane".

// ---------- NTFS ----------

type orphanRec struct {
	abs       int64 // posizione del record sul disco
	recNo     uint32
	seq       uint16
	inUse     bool
	isDir     bool
	name      string
	parent    uint64
	parentSeq uint16
	mtime     time.Time
	size      int64
	runs      []Run // Off = LCN, Len = numero di cluster (geometria da stabilire)
	resident  []byte
	special   bool // compresso/cifrato
}

// parseOrphanRecord interpreta un record "FILE" trovato sul disco.
func parseOrphanRecord(raw []byte, abs int64) *orphanRec {
	if len(raw) < 1024 || string(raw[0:4]) != "FILE" {
		return nil
	}
	recSize := int(le32(raw, 0x1C))
	if recSize != 1024 && recSize != 4096 {
		recSize = 1024
	}
	if recSize > len(raw) {
		return nil
	}
	rec := fixupRecord(append([]byte(nil), raw[:recSize]...))
	if rec == nil || le16(rec, 0x14) < 0x30 || int(le16(rec, 0x14)) >= recSize {
		return nil
	}
	if le64(rec, 0x20)&0x0000FFFFFFFFFFFF != 0 {
		return nil // record di estensione
	}
	o := &orphanRec{abs: abs, recNo: le32(rec, 0x2C), seq: le16(rec, 0x10)}
	fl := le16(rec, 0x16)
	o.inUse, o.isDir = fl&1 != 0, fl&2 != 0
	v := &ntfsVol{cs: 1}
	nameNS := -1
	iterAttrs(rec, func(a attr) {
		switch a.typ {
		case 0x10:
			if val := residentValue(a); len(val) >= 16 {
				o.mtime = filetime(le64(val, 8))
			}
		case 0x30:
			val := residentValue(a)
			if len(val) < 0x42 {
				return
			}
			nl, ns := int(val[0x40]), int(val[0x41])
			if 0x42+nl*2 > len(val) || (nameNS != -1 && (ns == 2 || nameNS != 2)) {
				return
			}
			u := make([]uint16, nl)
			for k := range u {
				u[k] = le16(val, 0x42+2*k)
			}
			o.name, nameNS = string(utf16.Decode(u)), ns
			pr := le64(val, 0)
			o.parent, o.parentSeq = pr&0x0000FFFFFFFFFFFF, uint16(pr>>48)
			if o.size == 0 {
				o.size = int64(le64(val, 0x30))
			}
			if o.mtime.IsZero() {
				o.mtime = filetime(le64(val, 0x10))
			}
		case 0x80:
			if a.nameLen != 0 {
				return
			}
			if a.flags&0x4001 != 0 {
				o.special = true
			}
			if !a.nonRes {
				if val := residentValue(a); val != nil {
					o.resident = append([]byte(nil), val...)
					o.size = int64(len(val))
				}
				return
			}
			if len(a.body) < 0x40 || le64(a.body, 0x10) != 0 {
				return
			}
			ro := int(le16(a.body, 0x20))
			if ro >= len(a.body) {
				return
			}
			runs, ok := v.decodeRuns(a.body[ro:])
			if ok {
				o.runs = runs
				o.size = int64(le64(a.body, 0x30))
			}
		}
	})
	if o.name == "" {
		return nil
	}
	return o
}

type ntfsGeom struct {
	base int64
	cs   int64
}

// resolveOrphanNTFS trasforma i record trovati in file recuperabili.
// geoms: geometrie candidate (inizio partizione e dimensione cluster).
func resolveOrphanNTFS(d *Disk, recs []*orphanRec, geoms []ntfsGeom, emit func(*Item)) int {
	if len(recs) == 0 {
		return 0
	}
	// sceglie la geometria con più corrispondenze tra estensione e contenuto
	best, bestScore := ntfsGeom{}, -1
	for _, g := range dedupGeoms(geoms) {
		score := 0
		tried := 0
		for _, r := range recs {
			if r.isDir || len(r.runs) == 0 || r.runs[0].Off < 0 || tried > 200 {
				continue
			}
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(r.name), "."))
			off := g.base + r.runs[0].Off*g.cs
			if off < 0 || off >= d.Size {
				continue
			}
			known, ok := magicMatches(ext, d.bytes(off, 16))
			if !known {
				continue
			}
			tried++
			if ok {
				score++
			}
		}
		if score > bestScore {
			best, bestScore = g, score
		}
	}
	if bestScore <= 0 {
		return 0
	}
	byNo := map[uint32]*orphanRec{}
	for _, r := range recs {
		if old, ok := byNo[r.recNo]; !ok || (r.isDir && !old.isDir) {
			byNo[r.recNo] = r
		}
	}
	recycle := recycleNames(recs)
	cache := map[uint32]string{}
	var path func(ref uint64, depth int) string
	path = func(ref uint64, depth int) string {
		if ref == 5 {
			return ""
		}
		if depth > 48 {
			return "[Cartella sconosciuta]"
		}
		r, ok := byNo[uint32(ref)]
		if !ok || !r.isDir {
			return "[Cartella sconosciuta]"
		}
		if p, ok := cache[r.recNo]; ok {
			return p
		}
		name := r.name
		if orig, ok := recycle[recycleKey(r.parent, r.name)]; ok {
			name = filepath.Base(winPath(orig))
		}
		p := name
		if pp := path(r.parent, depth+1); pp != "" {
			p = pp + "\\" + name
		}
		cache[r.recNo] = p
		return p
	}
	n := 0
	seen := map[int64]bool{}
	for _, r := range recs {
		if r.isDir || r.special || r.size <= 0 || categoryOf(r.name) == "" || r.recNo < 24 {
			continue
		}
		it := &Item{Name: r.name, Named: true, Source: "NTFS", Deleted: true, Size: r.size,
			Note: "trovato in una MFT precedente (disco formattato)"}
		if r.resident != nil {
			it.resident = r.resident
		} else {
			var have int64
			for _, run := range r.runs {
				if run.Off < 0 {
					it.runs = append(it.runs, Run{-1, run.Len * best.cs})
				} else {
					it.runs = append(it.runs, Run{best.base + run.Off*best.cs, run.Len * best.cs})
				}
				have += run.Len * best.cs
			}
			if have < r.size || len(it.runs) == 0 {
				continue
			}
			if seen[it.runs[0].Off] {
				continue
			}
			seen[it.runs[0].Off] = true
		}
		it.Dir = path(r.parent, 0)
		applyRecycle(it, recycle, r.parent)
		it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(it.Name), "."))
		it.Cat = categoryOf(it.Name)
		it.setTime(r.mtime)
		it.Status = StVerificare
		emit(it)
		n++
	}
	return n
}

func dedupGeoms(g []ntfsGeom) []ntfsGeom {
	seen := map[ntfsGeom]bool{}
	var out []ntfsGeom
	for _, x := range g {
		if x.cs > 0 && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// ---------- Cestino di Windows ($Recycle.Bin) ----------

func recycleKey(parent uint64, name string) string {
	if len(name) < 3 {
		return ""
	}
	return fmt.Sprintf("%d|%s", parent, strings.ToUpper(name[2:]))
}

// parseRecycleInfo legge un file $I (percorso originale e data di eliminazione).
func parseRecycleInfo(b []byte) (string, time.Time) {
	if len(b) < 28 {
		return "", time.Time{}
	}
	ver := le64(b, 0)
	when := filetime(le64(b, 16))
	var u []uint16
	switch ver {
	case 1:
		for i := 24; i+2 <= len(b) && i < 24+520; i += 2 {
			c := le16(b, i)
			if c == 0 {
				break
			}
			u = append(u, c)
		}
	case 2:
		n := int(le32(b, 24))
		for i := 0; i < n && 28+2*i+2 <= len(b); i++ {
			c := le16(b, 28+2*i)
			if c == 0 {
				break
			}
			u = append(u, c)
		}
	default:
		return "", time.Time{}
	}
	return string(utf16.Decode(u)), when
}

type recycleInfo struct {
	path string
	when time.Time
}

// recycleNames associa ogni $Rxxxx al percorso originale indicato dal $Ixxxx.
func recycleNames(recs []*orphanRec) map[string]string {
	m := map[string]string{}
	for _, r := range recs {
		if strings.HasPrefix(r.name, "$I") && r.resident != nil {
			if p, _ := parseRecycleInfo(r.resident); p != "" {
				m[recycleKey(r.parent, "$R"+r.name[2:])] = p
			}
		}
	}
	return m
}

func winPath(p string) string { return strings.ReplaceAll(p, "/", "\\") }

func winBase(p string) string {
	p = winPath(p)
	if i := strings.LastIndex(p, "\\"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func winDir(p string) string {
	p = winPath(p)
	if i := strings.LastIndex(p, "\\"); i >= 0 {
		return p[:i]
	}
	return ""
}

// applyRecycle sostituisce i nomi $Rxxxx con il nome originale.
func applyRecycle(it *Item, recycle map[string]string, parent uint64) {
	if !strings.HasPrefix(it.Name, "$R") {
		return
	}
	if orig, ok := recycle[recycleKey(parent, it.Name)]; ok {
		it.Name = winBase(orig)
		dir := winDir(orig)
		if len(dir) >= 2 && dir[1] == ':' {
			dir = dir[3:]
		}
		it.Dir = "Cestino\\" + dir
		it.Note = joinNote(it.Note, "era nel Cestino: "+winPath(orig))
	}
}

// ---------- FAT: directory orfane ----------

type fatOrphanDir struct {
	abs     int64
	self    uint32
	parent  uint32
	entries []fatEntry
}

// isFATDirStart riconosce l'inizio di un cluster di directory FAT ("." e "..").
func isFATDirStart(b []byte) bool {
	return len(b) >= 64 && bytes.Equal(b[0:11], []byte(".          ")) && b[11]&0x10 != 0 &&
		bytes.Equal(b[32:43], []byte("..         ")) && b[43]&0x10 != 0
}

func parseFATOrphan(d *Disk, abs int64) *fatOrphanDir {
	data := d.bytes(abs, 64<<10)
	v := &fatVol{typ: "FAT32"}
	od := &fatOrphanDir{abs: abs}
	od.self = uint32(le16(data, 20))<<16 | uint32(le16(data, 26))
	od.parent = uint32(le16(data, 52))<<16 | uint32(le16(data, 58))
	// fine della directory: prima voce nulla
	end := len(data)
	for i := 64; i+32 <= len(data); i += 32 {
		if data[i] == 0 {
			end = i
			break
		}
	}
	od.entries = v.parseDir(data[:end])
	if od.self < 2 {
		return nil
	}
	return od
}

type fatGeom struct {
	dataOff int64
	cs      int64
	fatBits int
}

// solveFATGeom ricava inizio area dati e dimensione cluster confrontando le
// posizioni di due directory orfane con i loro numeri di cluster.
func solveFATGeom(dirs []*fatOrphanDir) []fatGeom {
	votes := map[fatGeom]int{}
	for i := 0; i < len(dirs) && i < 200; i++ {
		for j := i + 1; j < len(dirs) && j < 200; j++ {
			a, b := dirs[i], dirs[j]
			dc := int64(a.self) - int64(b.self)
			if dc == 0 {
				continue
			}
			dx := a.abs - b.abs
			if dx%dc != 0 {
				continue
			}
			cs := dx / dc
			if cs < 512 || cs > 256<<10 || cs&(cs-1) != 0 {
				continue
			}
			votes[fatGeom{a.abs - int64(a.self-2)*cs, cs, 32}]++
		}
	}
	var out []fatGeom
	for g := range votes {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return votes[out[i]] > votes[out[j]] })
	return out
}

func resolveOrphanFAT(d *Disk, dirs []*fatOrphanDir, geoms []fatGeom, emit func(*Item)) int {
	if len(dirs) == 0 {
		return 0
	}
	var g fatGeom
	found := false
	for _, cand := range append(geoms, solveFATGeom(dirs)...) {
		// la geometria deve collocare le directory dove sono state trovate
		ok := 0
		for _, od := range dirs {
			if cand.dataOff+int64(od.self-2)*cand.cs == od.abs {
				ok++
			}
		}
		if ok*2 >= len(dirs) {
			g, found = cand, true
			break
		}
	}
	if !found {
		return 0
	}
	byClus := map[uint32]*fatOrphanDir{}
	for _, od := range dirs {
		byClus[od.self] = od
	}
	// nome di ogni directory: dalla voce che la punta nella directory padre
	names := map[uint32]string{}
	for _, od := range dirs {
		for _, e := range od.entries {
			if e.isDir {
				names[e.clus] = e.name
			}
		}
	}
	lost := map[uint32]string{}
	var path func(c uint32, depth int) string
	path = func(c uint32, depth int) string {
		od, ok := byClus[c]
		if !ok || depth > 32 {
			return ""
		}
		name, ok := names[c]
		if !ok {
			if _, ok := lost[c]; !ok {
				lost[c] = fmt.Sprintf("Cartella ritrovata %d", len(lost)+1)
			}
			name = lost[c]
		}
		if od.parent == 0 || byClus[od.parent] == nil {
			return name
		}
		return path(od.parent, depth+1) + "\\" + name
	}
	n := 0
	for _, od := range dirs {
		dir := path(od.self, 0)
		for _, e := range od.entries {
			if e.isDir || e.size <= 0 || categoryOf(e.name) == "" || e.clus < 2 {
				continue
			}
			off := g.dataOff + int64(e.clus-2)*g.cs
			if off < 0 || off+e.size > d.Size {
				continue
			}
			nclus := (e.size + g.cs - 1) / g.cs
			it := &Item{Name: e.name, Dir: dir, Named: e.named, Source: "FAT", Deleted: true, Size: e.size,
				runs: []Run{{off, nclus * g.cs}}, Status: StVerificare, Note: "trovato in una cartella precedente (disco formattato)"}
			it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(e.name), "."))
			it.Cat = categoryOf(e.name)
			it.setTime(dosDateTime(le16(e.entry, 24), le16(e.entry, 22)))
			emit(it)
			n++
		}
	}
	return n
}

// ---------- exFAT: gruppi di voci orfani ----------

type exfatOrphan struct {
	abs     int64 // posizione della voce 0x85
	name    string
	isDir   bool
	first   uint32
	size    int64
	noChain bool
	mtime   time.Time
	deleted bool
}

func exfatSetChecksum(b []byte) uint16 {
	var sum uint16
	for i := 0; i < len(b); i++ {
		if i == 2 || i == 3 {
			continue
		}
		sum = (sum<<15 | sum>>1) + uint16(b[i])
	}
	return sum
}

// parseExfatSet verifica e interpreta un gruppo di voci exFAT che inizia in b.
func parseExfatSet(b []byte, abs int64) *exfatOrphan {
	if len(b) < 96 || (b[0] != 0x85 && b[0] != 0x05) {
		return nil
	}
	sec := int(b[1])
	if sec < 2 || sec > 18 || 32*(sec+1) > len(b) {
		return nil
	}
	set := b[:32*(sec+1)]
	if exfatSetChecksum(set) != le16(set, 2) {
		return nil
	}
	st := set[32:]
	if st[0]&0x7F != 0x40 {
		return nil
	}
	nl := int(st[3])
	var u []uint16
	for k := 2; k <= sec && len(u) < nl; k++ {
		ne := set[32*k:]
		if ne[0]&0x7F != 0x41 {
			return nil
		}
		for j := 0; j < 15 && len(u) < nl; j++ {
			u = append(u, le16(ne, 2+2*j))
		}
	}
	if len(u) == 0 {
		return nil
	}
	return &exfatOrphan{abs: abs, name: string(utf16.Decode(u)), isDir: le16(set, 4)&0x10 != 0,
		first: le32(st, 20), size: int64(le64(st, 24)), noChain: st[1]&2 != 0,
		mtime: exfatTime(le32(set, 12)), deleted: b[0] == 0x05}
}

type exfatGeom struct {
	heap int64
	cs   int64
}

func resolveOrphanExFAT(d *Disk, sets []*exfatOrphan, g exfatGeom, emit func(*Item)) int {
	if len(sets) == 0 || g.cs == 0 {
		return 0
	}
	clusOf := func(abs int64) uint32 { return uint32((abs-g.heap)/g.cs) + 2 }
	// directory: cluster iniziale -> (nome, cluster della directory che la contiene)
	type dinfo struct {
		name   string
		parent uint32
		nclus  uint32
	}
	dirs := map[uint32]dinfo{}
	for _, s := range sets {
		if s.isDir {
			n := uint32((s.size + g.cs - 1) / g.cs)
			if n == 0 || n > 4096 {
				n = 1
			}
			dirs[s.first] = dinfo{s.name, clusOf(s.abs), n}
		}
	}
	// le directory possono occupare più cluster contigui
	dirStart := func(c uint32) (uint32, bool) {
		for k := uint32(0); k < 4096 && c >= 2+k; k++ {
			if di, ok := dirs[c-k]; ok {
				return c - k, k < di.nclus
			}
		}
		return c, false
	}
	lost := map[uint32]string{}
	var path func(c uint32, depth int) string
	path = func(c uint32, depth int) string {
		start, ok := dirStart(c)
		if !ok {
			// cartella il cui nome era nella directory principale (cancellata)
			if _, k := lost[c]; !k {
				lost[c] = fmt.Sprintf("Cartella ritrovata %d", len(lost)+1)
			}
			return lost[c]
		}
		c = start
		di := dirs[c]
		if depth > 32 {
			return ""
		}
		pp := path(di.parent, depth+1)
		if pp == "" {
			return di.name
		}
		return pp + "\\" + di.name
	}
	n := 0
	for _, s := range sets {
		if s.isDir || s.size <= 0 || categoryOf(s.name) == "" || s.first < 2 {
			continue
		}
		off := g.heap + int64(s.first-2)*g.cs
		if off < 0 || off+s.size > d.Size {
			continue
		}
		nclus := (s.size + g.cs - 1) / g.cs
		it := &Item{Name: s.name, Dir: path(clusOf(s.abs), 0), Named: true, Source: "exFAT", Deleted: true, Size: s.size,
			runs: []Run{{off, nclus * g.cs}}, Status: StVerificare, Note: "trovato in una cartella precedente"}
		it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(s.name), "."))
		it.Cat = categoryOf(s.name)
		it.setTime(s.mtime)
		emit(it)
		n++
	}
	return n
}
