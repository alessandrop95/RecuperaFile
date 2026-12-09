package main

import (
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

type ntfsVol struct {
	d             *Disk
	base          int64
	cs            int64 // dimensione cluster
	totalClusters int64
	recSize       int
	mftRuns       []Run
	mftSize       int64
	bitmap        []byte
	recycle       map[string]string // $Rxxxx -> percorso originale
}

type dataPiece struct {
	startVCN int64
	runs     []Run
	realSize int64
	resident []byte
	flags    uint16
}

type ntfsDir struct {
	name      string
	parent    uint64
	parentSeq uint16
	seq       uint16
	inUse     bool
}

type ntfsFile struct {
	num       uint64
	inUse     bool
	name      string
	parent    uint64
	parentSeq uint16
	fnSize    int64
	mtime     time.Time
	pieces    []dataPiece
	attrList  bool
}

func openNTFS(d *Disk, p Partition) (*ntfsVol, error) {
	b := d.bytes(p.bootOff, 512)
	bps := int64(le16(b, 0x0B))
	spcRaw := b[0x0D]
	var spc int64
	if spcRaw <= 0x80 {
		spc = int64(spcRaw)
	} else {
		spc = 1 << (256 - int(spcRaw))
	}
	if bps < 256 || bps > 4096 || spc == 0 {
		return nil, errors.New("settore di avvio NTFS non valido")
	}
	v := &ntfsVol{d: d, base: p.Offset, cs: bps * spc}
	v.totalClusters = int64(le64(b, 0x28)) * bps / v.cs
	cpr := int8(b[0x40])
	if cpr > 0 {
		v.recSize = int(int64(cpr) * v.cs)
	} else {
		v.recSize = 1 << uint(-cpr)
	}
	if v.recSize < 512 || v.recSize > 65536 {
		return nil, errors.New("dimensione record MFT non valida")
	}
	mftLCN := int64(le64(b, 0x30))
	mirrLCN := int64(le64(b, 0x38))
	for _, lcn := range []int64{mftLCN, mirrLCN} {
		rec := v.readRaw(v.base+lcn*v.cs, v.recSize)
		if rec == nil {
			continue
		}
		pieces, _, ok := v.dataPieces(rec)
		if !ok || len(pieces) == 0 {
			continue
		}
		for _, pc := range pieces {
			if pc.startVCN == 0 {
				v.mftSize = pc.realSize
			}
			v.mftRuns = append(v.mftRuns, pc.runs...)
		}
		if v.mftSize > 0 {
			break
		}
	}
	if v.mftSize == 0 {
		return nil, errors.New("MFT non leggibile")
	}
	// $Bitmap (record 6)
	if rec := v.record(6); rec != nil {
		if pieces, _, ok := v.dataPieces(rec); ok {
			for _, pc := range pieces {
				if pc.startVCN != 0 {
					continue
				}
				it := &Item{Size: pc.realSize, runs: pc.runs, resident: pc.resident}
				if it.Size > 0 && it.Size < 1<<30 {
					bm := make([]byte, it.Size)
					newItemReader(d, it).ReadAt(bm, 0)
					v.bitmap = bm
				}
			}
		}
	}
	return v, nil
}

// readRaw legge un record e applica le correzioni "fixup".
func (v *ntfsVol) readRaw(off int64, n int) []byte {
	rec := v.d.bytes(off, n)
	return fixupRecord(rec)
}

func fixupRecord(rec []byte) []byte {
	if string(rec[0:4]) != "FILE" {
		return nil
	}
	usaOff := int(le16(rec, 4))
	usaCnt := int(le16(rec, 6))
	if usaOff < 0x28-0x10 || usaOff+usaCnt*2 > len(rec) || usaCnt < 2 {
		return rec
	}
	for i := 1; i < usaCnt; i++ {
		pos := i*512 - 2
		if pos+2 > len(rec) {
			break
		}
		rec[pos] = rec[usaOff+i*2]
		rec[pos+1] = rec[usaOff+i*2+1]
	}
	return rec
}

func (v *ntfsVol) record(num int64) []byte {
	it := &Item{Size: v.mftSize, runs: v.mftRuns}
	off := num * int64(v.recSize)
	if off+int64(v.recSize) > v.mftSize {
		return nil
	}
	buf := make([]byte, v.recSize)
	newItemReader(v.d, it).ReadAt(buf, off)
	return fixupRecord(buf)
}

// decodeRuns interpreta una runlist NTFS.
func (v *ntfsVol) decodeRuns(b []byte) ([]Run, bool) {
	var runs []Run
	var lcn int64
	i := 0
	for i < len(b) && b[i] != 0 {
		h := b[i]
		ln := int(h & 0x0F)
		lo := int(h >> 4)
		i++
		if ln == 0 || ln > 8 || lo > 8 || i+ln+lo > len(b) {
			return runs, false
		}
		var length int64
		for k := 0; k < ln; k++ {
			length |= int64(b[i+k]) << (8 * k)
		}
		i += ln
		if lo == 0 {
			runs = append(runs, Run{Off: -1, Len: length * v.cs})
			continue
		}
		var delta int64
		for k := 0; k < lo; k++ {
			delta |= int64(b[i+k]) << (8 * k)
		}
		if b[i+lo-1]&0x80 != 0 { // segno
			delta -= 1 << (8 * lo)
		}
		i += lo
		lcn += delta
		if lcn < 0 || length <= 0 || (v.totalClusters > 0 && lcn+length > v.totalClusters+1) {
			return runs, false
		}
		runs = append(runs, Run{Off: v.base + lcn*v.cs, Len: length * v.cs})
	}
	return runs, true
}

type attr struct {
	typ     uint32
	nonRes  bool
	nameLen int
	flags   uint16
	body    []byte
}

func iterAttrs(rec []byte, fn func(a attr)) {
	off := int(le16(rec, 0x14))
	for off+16 <= len(rec) {
		typ := le32(rec, off)
		if typ == 0xFFFFFFFF {
			return
		}
		ln := int(le32(rec, off+4))
		if ln < 16 || off+ln > len(rec) {
			return
		}
		a := attr{typ: typ, nonRes: rec[off+8] != 0, nameLen: int(rec[off+9]), flags: le16(rec, off+0x0C), body: rec[off : off+ln]}
		fn(a)
		off += ln
	}
}

func residentValue(a attr) []byte {
	if len(a.body) < 0x18 {
		return nil
	}
	vl := int(le32(a.body, 0x10))
	vo := int(le16(a.body, 0x14))
	if vo+vl > len(a.body) {
		return nil
	}
	return a.body[vo : vo+vl]
}

// dataPieces estrae i frammenti dell'attributo $DATA principale.
func (v *ntfsVol) dataPieces(rec []byte) ([]dataPiece, bool, bool) {
	var pieces []dataPiece
	attrList := false
	ok := true
	iterAttrs(rec, func(a attr) {
		if a.typ == 0x20 {
			attrList = true
		}
		if a.typ != 0x80 || a.nameLen != 0 {
			return
		}
		if !a.nonRes {
			val := residentValue(a)
			if val != nil {
				cp := append([]byte(nil), val...)
				pieces = append(pieces, dataPiece{resident: cp, realSize: int64(len(cp)), flags: a.flags})
			}
			return
		}
		if len(a.body) < 0x40 {
			ok = false
			return
		}
		start := int64(le64(a.body, 0x10))
		ro := int(le16(a.body, 0x20))
		if ro >= len(a.body) {
			ok = false
			return
		}
		runs, good := v.decodeRuns(a.body[ro:])
		if !good {
			ok = false
		}
		pieces = append(pieces, dataPiece{startVCN: start, runs: runs, realSize: int64(le64(a.body, 0x30)), flags: a.flags})
	})
	return pieces, attrList, ok
}

func ntfsScan(ctx *ScanCtx) (Allocator, error) {
	v, err := openNTFS(ctx.d, ctx.part)
	if err != nil {
		return nil, err
	}
	ctx.clusterSize = v.cs
	ctx.ntfsGeo = &ntfsGeom{base: v.base, cs: v.cs}
	total := v.mftSize / int64(v.recSize)
	dirs := map[uint64]ntfsDir{}
	var files []*ntfsFile
	ext := map[uint64][]dataPiece{}

	mftItem := &Item{Size: v.mftSize, runs: v.mftRuns}
	mr := newItemReader(v.d, mftItem)
	const batch = 1024
	buf := make([]byte, batch*v.recSize)
	for start := int64(0); start < total; start += batch {
		if ctx.cancelled() {
			return nil, errCancelled
		}
		n := int64(batch)
		if start+n > total {
			n = total - start
		}
		mr.ReadAt(buf[:n*int64(v.recSize)], start*int64(v.recSize))
		for i := int64(0); i < n; i++ {
			num := uint64(start + i)
			raw := buf[i*int64(v.recSize) : (i+1)*int64(v.recSize)]
			if string(raw[0:4]) != "FILE" || num < 24 {
				continue
			}
			rec := fixupRecord(append([]byte(nil), raw...))
			v.parseRecord(num, rec, ctx.includeExisting, dirs, &files, ext)
		}
		ctx.progress(start+n, total)
	}

	var alloc Allocator
	if v.bitmap != nil {
		bm := v.bitmap
		alloc = func(abs int64) (bool, bool) {
			if abs < v.base {
				return false, false
			}
			c := (abs - v.base) / v.cs
			if c >= v.totalClusters {
				return false, false
			}
			return bitSet(bm, c), true
		}
	}

	pathCache := map[uint64]string{}
	var dirPath func(ref uint64, seq uint16, depth int) string
	dirPath = func(ref uint64, seq uint16, depth int) string {
		if ref == 5 {
			return ""
		}
		if depth > 64 {
			return "[Cartella sconosciuta]"
		}
		dd, ok := dirs[ref]
		if !ok || !(dd.seq == seq || (!dd.inUse && dd.seq == seq+1) || seq == 0) {
			return "[Cartella sconosciuta]"
		}
		if p, ok := pathCache[ref]; ok {
			return p
		}
		parent := dirPath(dd.parent, dd.parentSeq, depth+1)
		p := dd.name
		if orig, ok := v.recycle[recycleKey(dd.parent, dd.name)]; ok {
			p = winBase(orig)
		}
		if parent != "" {
			p = parent + "\\" + dd.name
		}
		pathCache[ref] = p
		return p
	}

	for _, f := range files {
		pieces := f.pieces
		if f.attrList {
			pieces = append(pieces, ext[f.num]...)
		}
		if len(pieces) == 0 {
			continue
		}
		sort.Slice(pieces, func(i, j int) bool { return pieces[i].startVCN < pieces[j].startVCN })
		it := &Item{Name: f.name, Named: true, Source: "NTFS", Deleted: !f.inUse, Part: ctx.part.Index}
		it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(f.name), "."))
		it.Cat = categoryOf(f.name)
		it.Dir = dirPath(f.parent, f.parentSeq, 0)
		it.setTime(f.mtime)
		applyRecycle(it, v.recycle, f.parent)
		inBin := strings.HasPrefix(f.name, "$R")
		if inBin && strings.Contains(strings.ToUpper(it.Dir), "$RECYCLE.BIN") {
			// file in una cartella eliminata finita nel Cestino
			it.Dir = strings.Replace(it.Dir, "$Recycle.Bin", "Cestino", 1)
		}
		it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(it.Name), "."))
		it.Cat = categoryOf(it.Name)
		skip := false
		for _, pc := range pieces {
			if pc.flags&0x0001 != 0 || pc.flags&0x4000 != 0 {
				skip = true
			}
			if pc.resident != nil {
				it.resident = pc.resident
				it.Size = pc.realSize
				continue
			}
			if pc.startVCN == 0 {
				it.Size = pc.realSize
			}
			it.runs = append(it.runs, pc.runs...)
		}
		if skip {
			continue // file compressi o cifrati da NTFS: non supportati
		}
		if it.Size == 0 {
			it.Size = f.fnSize
		}
		if it.Size <= 0 {
			continue
		}
		if it.resident == nil {
			var have int64
			for _, r := range it.runs {
				have += r.Len
			}
			if have < it.Size {
				it.Note = "dati incompleti"
				if have == 0 {
					continue
				}
			}
		}
		switch {
		case f.inUse && inBin:
			it.Status = StOttimo
			it.Deleted = true
			it.Note = strings.TrimSpace(it.Note + " · ancora nel Cestino")
		case f.inUse:
			it.Status = StIntegro
		case it.resident != nil:
			it.Status = StOttimo
		case v.bitmap != nil:
			var used, tot int64
			remaining := it.Size
			for _, r := range it.runs {
				if remaining <= 0 {
					break
				}
				l := r.Len
				if l > remaining {
					l = remaining
				}
				remaining -= l
				if r.Off < 0 {
					continue
				}
				c0 := (r.Off - v.base) / v.cs
				nc := (l + v.cs - 1) / v.cs
				for c := c0; c < c0+nc; c++ {
					tot++
					if bitSet(v.bitmap, c) {
						used++
					}
				}
			}
			it.Status = statusFromCounts(used, tot)
		default:
			it.Status = StVerificare
		}
		ctx.emit(it)
	}
	return alloc, nil
}

func (v *ntfsVol) parseRecord(num uint64, rec []byte, includeExisting bool, dirs map[uint64]ntfsDir, files *[]*ntfsFile, ext map[uint64][]dataPiece) {
	if rec == nil || len(rec) < 0x30 {
		return
	}
	flags := le16(rec, 0x16)
	inUse := flags&1 != 0
	isDir := flags&2 != 0
	seq := le16(rec, 0x10)
	baseRef := le64(rec, 0x20) & 0x0000FFFFFFFFFFFF
	if baseRef != 0 {
		if pieces, _, _ := v.dataPieces(rec); len(pieces) > 0 {
			ext[baseRef] = append(ext[baseRef], pieces...)
		}
		return
	}
	var name string
	nameNS := -1
	var parent uint64
	var parentSeq uint16
	var fnSize int64
	var mtime time.Time
	iterAttrs(rec, func(a attr) {
		switch a.typ {
		case 0x10:
			val := residentValue(a)
			if len(val) >= 16 {
				mtime = filetime(le64(val, 8))
			}
		case 0x30:
			val := residentValue(a)
			if len(val) < 0x42 {
				return
			}
			nl := int(val[0x40])
			ns := int(val[0x41])
			if 0x42+nl*2 > len(val) {
				return
			}
			if nameNS != -1 && ns == 2 { // preferisci il nome lungo al nome 8.3
				return
			}
			if nameNS != -1 && nameNS != 2 {
				return
			}
			u := make([]uint16, nl)
			for k := 0; k < nl; k++ {
				u[k] = le16(val, 0x42+2*k)
			}
			name = string(utf16.Decode(u))
			nameNS = ns
			pr := le64(val, 0)
			parent = pr & 0x0000FFFFFFFFFFFF
			parentSeq = uint16(pr >> 48)
			fnSize = int64(le64(val, 0x30))
			if mtime.IsZero() {
				mtime = filetime(le64(val, 0x10))
			}
		}
	})
	if name == "" {
		return
	}
	if isDir {
		dirs[num] = ntfsDir{name: name, parent: parent, parentSeq: parentSeq, seq: seq, inUse: inUse}
		return
	}
	if strings.HasPrefix(name, "$I") && len(name) > 2 {
		if pieces, _, _ := v.dataPieces(rec); len(pieces) > 0 && pieces[0].resident != nil {
			if orig, _ := parseRecycleInfo(pieces[0].resident); orig != "" {
				if v.recycle == nil {
					v.recycle = map[string]string{}
				}
				v.recycle[recycleKey(parent, "$R"+name[2:])] = orig
			}
		}
		return
	}
	inBin := strings.HasPrefix(name, "$R")
	if inUse && !includeExisting && !inBin {
		return
	}
	if categoryOf(name) == "" {
		return
	}
	pieces, attrList, _ := v.dataPieces(rec)
	*files = append(*files, &ntfsFile{num: num, inUse: inUse, name: name, parent: parent, parentSeq: parentSeq, fnSize: fnSize, mtime: mtime, pieces: pieces, attrList: attrList})
}
