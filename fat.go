package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

type fatVol struct {
	d        *Disk
	base     int64
	typ      string // FAT12, FAT16, FAT32
	bps      int64
	cs       int64
	fatOff   int64
	fatSize  int64
	rootOff  int64 // FAT12/16
	rootSize int64
	rootClus uint32
	dataOff  int64
	clusters uint32 // numero di cluster di dati
	fat      []uint32
}

type fatBoot struct {
	typ string
}

func parseFATBoot(b []byte) (*fatBoot, error) {
	if !isFATBoot(b) {
		return nil, errors.New("non FAT")
	}
	bps := int64(le16(b, 11))
	spc := int64(b[13])
	res := int64(le16(b, 14))
	nf := int64(b[16])
	rootEnt := int64(le16(b, 17))
	tot := int64(le16(b, 19))
	if tot == 0 {
		tot = int64(le32(b, 32))
	}
	fsz := int64(le16(b, 22))
	if fsz == 0 {
		fsz = int64(le32(b, 36))
	}
	rootSec := (rootEnt*32 + bps - 1) / bps
	dataSec := tot - res - nf*fsz - rootSec
	if dataSec <= 0 {
		return nil, errors.New("geometria FAT non valida")
	}
	cl := dataSec / spc
	t := "FAT32"
	if le16(b, 22) == 0 && rootEnt == 0 {
		// FAT32 dichiarato nel settore di avvio (come fanno Windows e Linux)
	} else if cl < 4085 {
		t = "FAT12"
	} else if cl < 65525 {
		t = "FAT16"
	}
	return &fatBoot{typ: t}, nil
}

func openFAT(d *Disk, p Partition) (*fatVol, error) {
	b := d.bytes(p.Offset, 512)
	fb, err := parseFATBoot(b)
	if err != nil {
		return nil, err
	}
	v := &fatVol{d: d, base: p.Offset, typ: fb.typ}
	v.bps = int64(le16(b, 11))
	v.cs = v.bps * int64(b[13])
	res := int64(le16(b, 14))
	nf := int64(b[16])
	rootEnt := int64(le16(b, 17))
	tot := int64(le16(b, 19))
	if tot == 0 {
		tot = int64(le32(b, 32))
	}
	fsz := int64(le16(b, 22))
	if fsz == 0 {
		fsz = int64(le32(b, 36))
	}
	v.fatOff = v.base + res*v.bps
	v.fatSize = fsz * v.bps
	v.rootOff = v.fatOff + nf*v.fatSize
	v.rootSize = ((rootEnt*32 + v.bps - 1) / v.bps) * v.bps
	v.dataOff = v.rootOff + v.rootSize
	v.clusters = uint32((tot*v.bps - (v.dataOff - v.base)) / v.cs)
	if v.typ == "FAT32" {
		v.rootClus = le32(b, 44)
		v.rootSize = 0
	}
	// carica la FAT
	raw := d.bytes(v.fatOff, int(v.fatSize))
	n := v.clusters + 2
	v.fat = make([]uint32, n)
	for i := uint32(0); i < n; i++ {
		switch v.typ {
		case "FAT32":
			if int(i)*4+4 <= len(raw) {
				v.fat[i] = le32(raw, int(i)*4) & 0x0FFFFFFF
			}
		case "FAT16":
			if int(i)*2+2 <= len(raw) {
				v.fat[i] = uint32(le16(raw, int(i)*2))
			}
		default:
			o := int(i) * 3 / 2
			if o+2 <= len(raw) {
				x := uint32(le16(raw, o))
				if i&1 == 1 {
					x >>= 4
				}
				v.fat[i] = x & 0xFFF
			}
		}
	}
	return v, nil
}

func (v *fatVol) eoc(x uint32) bool {
	switch v.typ {
	case "FAT32":
		return x >= 0x0FFFFFF8
	case "FAT16":
		return x >= 0xFFF8
	}
	return x >= 0xFF8
}

func (v *fatVol) clusterOff(c uint32) int64 { return v.dataOff + int64(c-2)*v.cs }

func (v *fatVol) validClus(c uint32) bool { return c >= 2 && c < v.clusters+2 }

// chain segue la catena FAT (per file esistenti).
func (v *fatVol) chain(start uint32, max int) []uint32 {
	var out []uint32
	seen := map[uint32]bool{}
	c := start
	for v.validClus(c) && !seen[c] && len(out) < max {
		seen[c] = true
		out = append(out, c)
		nx := v.fat[c]
		if v.eoc(nx) || nx == 0 {
			break
		}
		c = nx
	}
	return out
}

func runsFromClusters(v *fatVol, cl []uint32) []Run {
	var runs []Run
	for _, c := range cl {
		off := v.clusterOff(c)
		if n := len(runs); n > 0 && runs[n-1].Off+runs[n-1].Len == off {
			runs[n-1].Len += v.cs
		} else {
			runs = append(runs, Run{Off: off, Len: v.cs})
		}
	}
	return runs
}

type fatEntry struct {
	name    string
	named   bool
	deleted bool
	isDir   bool
	clus    uint32
	hiZero  bool
	size    int64
	entry   []byte
}

func lfnChecksum(sfn []byte) byte {
	var s byte
	for i := 0; i < 11; i++ {
		s = ((s & 1) << 7) + (s >> 1) + sfn[i]
	}
	return s
}

func sfnName(e []byte, first byte) string {
	nm := make([]byte, 11)
	copy(nm, e[:11])
	nm[0] = first
	base := strings.TrimRight(string(nm[:8]), " ")
	ext := strings.TrimRight(string(nm[8:11]), " ")
	if e[12]&0x08 != 0 {
		base = strings.ToLower(base)
	}
	if e[12]&0x10 != 0 {
		ext = strings.ToLower(ext)
	}
	if ext != "" {
		return base + "." + ext
	}
	return base
}

// parseDir interpreta le voci di una directory FAT.
func (v *fatVol) parseDir(data []byte) []fatEntry {
	var out []fatEntry
	type lfnPart struct {
		u  []uint16
		ck byte
	}
	var lfn []lfnPart
	for i := 0; i+32 <= len(data); i += 32 {
		e := data[i : i+32]
		if e[0] == 0x00 {
			break
		}
		attr := e[11]
		if attr == 0x0F {
			parts := make([]uint16, 0, 13)
			for _, o := range []int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30} {
				parts = append(parts, le16(e, o))
			}
			if e[0] != 0xE5 && e[0]&0x40 != 0 {
				lfn = nil
			}
			lfn = append(lfn, lfnPart{parts, e[13]})
			continue
		}
		pending := lfn
		lfn = nil
		if attr&0x08 != 0 { // etichetta di volume
			continue
		}
		deleted := e[0] == 0xE5
		if e[0] == '.' {
			continue
		}
		fe := fatEntry{deleted: deleted, isDir: attr&0x10 != 0, size: int64(le32(e, 28)), entry: e}
		hi := uint32(le16(e, 20))
		if v.typ != "FAT32" {
			hi = 0
		}
		fe.clus = hi<<16 | uint32(le16(e, 26))
		fe.hiZero = hi == 0
		first := e[0]
		if first == 0x05 {
			first = 0xE5
		}
		// nome lungo
		if len(pending) > 0 {
			ok := false
			sfn := make([]byte, 11)
			copy(sfn, e[:11])
			// tieni solo le voci LFN finali con lo stesso checksum
			want := pending[len(pending)-1].ck
			k0 := len(pending) - 1
			for k0 > 0 && pending[k0-1].ck == want {
				k0--
			}
			pending = pending[k0:]
			if !deleted {
				ok = lfnChecksum(sfn) == want
			} else {
				for c := 0x20; c < 0x100 && !ok; c++ {
					sfn[0] = byte(c)
					if lfnChecksum(sfn) == want {
						ok = true
						first = byte(c)
					}
				}
			}
			if ok {
				var u []uint16
				for k := len(pending) - 1; k >= 0; k-- {
					u = append(u, pending[k].u...)
				}
				for j, c := range u {
					if c == 0 {
						u = u[:j]
						break
					}
				}
				fe.name = string(utf16.Decode(u))
				fe.named = true
			}
		}
		if fe.name == "" {
			if deleted {
				fe.name = sfnName(e, '_')
				fe.named = false
				if first != 0xE5 && first >= 0x20 && first < 0x7F {
					fe.name = sfnName(e, first)
					fe.named = true
				}
			} else {
				fe.name = sfnName(e, first)
				fe.named = true
			}
		}
		out = append(out, fe)
	}
	return out
}

var extMagic = map[string][][]byte{
	"jpg": {{0xFF, 0xD8, 0xFF}}, "jpeg": {{0xFF, 0xD8, 0xFF}},
	"png":  {{0x89, 'P', 'N', 'G'}},
	"gif":  {[]byte("GIF8")},
	"pdf":  {[]byte("%PDF")},
	"docx": {[]byte("PK\x03\x04")}, "xlsx": {[]byte("PK\x03\x04")}, "pptx": {[]byte("PK\x03\x04")}, "zip": {[]byte("PK\x03\x04")},
	"doc": {{0xD0, 0xCF, 0x11, 0xE0}}, "xls": {{0xD0, 0xCF, 0x11, 0xE0}}, "ppt": {{0xD0, 0xCF, 0x11, 0xE0}},
	"avi": {[]byte("RIFF")}, "wav": {[]byte("RIFF")},
	"mkv": {{0x1A, 0x45, 0xDF, 0xA3}}, "webm": {{0x1A, 0x45, 0xDF, 0xA3}},
}

func magicMatches(ext string, b []byte) (known bool, ok bool) {
	switch ext {
	case "mp4", "mov", "m4v", "3gp", "heic", "heif", "insv", "cr3":
		return true, len(b) >= 8 && (string(b[4:8]) == "ftyp" || string(b[4:8]) == "wide" || string(b[4:8]) == "mdat" || string(b[4:8]) == "moov")
	}
	m, ok2 := extMagic[ext]
	if !ok2 {
		return false, false
	}
	for _, mm := range m {
		if bytes.HasPrefix(b, mm) {
			return true, true
		}
	}
	return true, false
}

func fatScan(ctx *ScanCtx) (Allocator, error) {
	v, err := openFAT(ctx.d, ctx.part)
	if err != nil {
		return nil, err
	}
	src := v.typ
	ctx.clusterSize = v.cs
	ctx.fatGeo = &fatGeom{dataOff: v.dataOff, cs: v.cs}
	visited := map[uint32]bool{}
	var walk func(data []byte, path string, depth int, parentDeleted bool)
	var dirsDone int64
	walk = func(data []byte, path string, depth int, parentDeleted bool) {
		if depth > 32 || ctx.cancelled() {
			return
		}
		dirsDone++
		ctx.progress(dirsDone, dirsDone+1)
		for _, fe := range v.parseDir(data) {
			if fe.isDir {
				if !v.validClus(fe.clus) || visited[fe.clus] {
					continue
				}
				visited[fe.clus] = true
				var dd []byte
				if fe.deleted || parentDeleted {
					// catena persa: leggiamo cluster contigui finché sembrano una directory
					dd = v.readDeletedDir(fe.clus)
				} else {
					cl := v.chain(fe.clus, 65536)
					for _, c := range cl {
						visited[c] = true
					}
					dd = make([]byte, int64(len(cl))*v.cs)
					newItemReader(v.d, &Item{Size: int64(len(dd)), runs: runsFromClusters(v, cl)}).ReadAt(dd, 0)
				}
				sub := fe.name
				if path != "" {
					sub = path + "\\" + fe.name
				}
				walk(dd, sub, depth+1, fe.deleted || parentDeleted)
				continue
			}
			deleted := fe.deleted || parentDeleted
			if !deleted && !ctx.includeExisting {
				continue
			}
			if categoryOf(fe.name) == "" || fe.size == 0 {
				continue
			}
			it := &Item{Name: fe.name, Dir: path, Named: fe.named, Source: src, Deleted: deleted, Size: fe.size, Part: ctx.part.Index}
			it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(fe.name), "."))
			it.Cat = categoryOf(fe.name)
			it.setTime(dosDateTime(le16(fe.entry, 24), le16(fe.entry, 22)))
			nclus := (fe.size + v.cs - 1) / v.cs
			if !deleted {
				cl := v.chain(fe.clus, int(nclus))
				it.runs = runsFromClusters(v, cl)
				it.Status = StIntegro
			} else {
				start := fe.clus
				if !v.validClus(start) {
					continue
				}
				// FAT32: Windows a volte azzera la parte alta del cluster iniziale
				if v.typ == "FAT32" && fe.hiZero {
					if known, ok := magicMatches(it.Ext, v.d.bytes(v.clusterOff(start), 16)); known && !ok {
						for hi := uint32(1); hi<<16 < v.clusters+2; hi++ {
							c := hi<<16 | start
							if !v.validClus(c) {
								break
							}
							if _, ok := magicMatches(it.Ext, v.d.bytes(v.clusterOff(c), 16)); ok {
								start = c
								break
							}
						}
					}
				}
				if int64(start)-2+nclus > int64(v.clusters) {
					continue
				}
				var used int64
				for c := int64(start); c < int64(start)+nclus; c++ {
					if v.fat[c] != 0 {
						used++
					}
				}
				it.runs = []Run{{Off: v.clusterOff(start), Len: nclus * v.cs}}
				it.Status = statusFromCounts(used, nclus)
				if used > 0 && used < nclus {
					// il file potrebbe essere stato scritto saltando i cluster occupati
					var alt []uint32
					for c := start; v.validClus(c) && int64(len(alt)) < nclus; c++ {
						if v.fat[c] == 0 {
							alt = append(alt, c)
						}
					}
					if int64(len(alt)) == nclus {
						it.altRuns = append(it.altRuns, runsFromClusters(v, alt))
					}
				}
			}
			ctx.emit(it)
		}
	}
	var root []byte
	if v.typ == "FAT32" {
		cl := v.chain(v.rootClus, 65536)
		for _, c := range cl {
			visited[c] = true
		}
		root = make([]byte, int64(len(cl))*v.cs)
		newItemReader(v.d, &Item{Size: int64(len(root)), runs: runsFromClusters(v, cl)}).ReadAt(root, 0)
	} else {
		root = v.d.bytes(v.rootOff, int(v.rootSize))
	}
	walk(root, "", 0, false)
	if ctx.cancelled() {
		return nil, errCancelled
	}
	alloc := func(abs int64) (bool, bool) {
		if abs < v.base {
			return false, false
		}
		if abs < v.dataOff {
			return true, true
		}
		c := uint32((abs-v.dataOff)/v.cs) + 2
		if !v.validClus(c) {
			return false, false
		}
		return v.fat[c] != 0, true
	}
	return alloc, nil
}

func (v *fatVol) readDeletedDir(start uint32) []byte {
	var out []byte
	for k := uint32(0); k < 16; k++ {
		c := start + k
		if !v.validClus(c) {
			break
		}
		b := v.d.bytes(v.clusterOff(c), int(v.cs))
		if k == 0 && !(b[0] == '.' && b[32] == '.' && b[33] == '.') {
			// non sembra una directory
			return nil
		}
		out = append(out, b...)
		end := false
		for i := 0; i+32 <= len(b); i += 32 {
			if b[i] == 0 {
				end = true
				break
			}
		}
		if end {
			break
		}
	}
	return out
}
