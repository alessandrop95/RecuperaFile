package main

import (
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

// File system HFS+ (dischi e chiavette formattati da Mac con macOS Extended).

type hfsExtent struct{ start, count uint32 }

type hfsFork struct {
	size    int64
	extents []hfsExtent
}

type hfsVol struct {
	d        *Disk
	base     int64 // inizio del volume HFS+
	bs       int64
	total    uint32
	catalog  hfsFork
	extFile  hfsFork
	alloc    hfsFork
	bitmap   []byte
	overflow map[uint32][]hfsExtent // estensioni aggiuntive dei file (fileID)
}

func parseFork(b []byte) hfsFork {
	f := hfsFork{size: int64(be64(b, 0))}
	for i := 0; i < 8; i++ {
		e := hfsExtent{be32(b, 16+8*i), be32(b, 20+8*i)}
		if e.count == 0 {
			break
		}
		f.extents = append(f.extents, e)
	}
	return f
}

func openHFS(d *Disk, p Partition) (*hfsVol, error) {
	base := p.Offset
	vh := d.bytes(base+1024, 512)
	if vh[0] == 'B' && vh[1] == 'D' { // involucro HFS con HFS+ incorporato
		if be16(vh, 0x7C) != 0x482B {
			return nil, errors.New("volume HFS classico non supportato")
		}
		alBlk := int64(be32(vh, 0x14))
		alSt := int64(be16(vh, 0x1C))
		start := int64(be16(vh, 0x7E))
		base = base + alSt*512 + start*alBlk
		vh = d.bytes(base+1024, 512)
	}
	if !(vh[0] == 'H' && (vh[1] == '+' || vh[1] == 'X')) {
		return nil, errors.New("intestazione HFS+ non valida")
	}
	v := &hfsVol{d: d, base: base, bs: int64(be32(vh, 40)), total: be32(vh, 44), overflow: map[uint32][]hfsExtent{}}
	if v.bs < 512 || v.bs > 1<<20 {
		return nil, errors.New("dimensione blocco HFS+ non valida")
	}
	v.alloc = parseFork(vh[112:])
	v.extFile = parseFork(vh[192:])
	v.catalog = parseFork(vh[272:])
	if bm := v.readFork(v.alloc, 0); bm != nil {
		v.bitmap = bm
	}
	return v, nil
}

func (v *hfsVol) runs(f hfsFork, more []hfsExtent) []Run {
	var runs []Run
	for _, e := range append(append([]hfsExtent(nil), f.extents...), more...) {
		runs = append(runs, Run{v.base + int64(e.start)*v.bs, int64(e.count) * v.bs})
	}
	return runs
}

func (v *hfsVol) readFork(f hfsFork, limit int64) []byte {
	size := f.size
	if limit > 0 && size > limit {
		size = limit
	}
	if size <= 0 || size > 256<<20 {
		return nil
	}
	b := make([]byte, size)
	newItemReader(v.d, &Item{Size: size, runs: v.runs(f, nil)}).ReadAt(b, 0)
	return b
}

// hfsName converte un nome HFS+ (UTF-16 big-endian decomposto) in testo.
func hfsName(b []byte, n int) string {
	u := make([]uint16, 0, n)
	for i := 0; i < n && 2*i+2 <= len(b); i++ {
		u = append(u, be16(b, 2*i))
	}
	return composeAccents(string(utf16.Decode(u)))
}

var composeTable = map[[2]rune]rune{}

func init() {
	base := "aeiouAEIOUcCnNyY"
	marks := map[rune]string{
		0x300: "àèìòùÀÈÌÒÙ", 0x301: "áéíóúÁÉÍÓÚ", 0x302: "âêîôûÂÊÎÔÛ", 0x308: "äëïöüÄËÏÖÜ",
	}
	for m, comp := range marks {
		cr := []rune(comp)
		for i, b := range []rune(base[:10]) {
			composeTable[[2]rune{b, m}] = cr[i]
		}
	}
	extra := map[[2]rune]rune{{'c', 0x327}: 'ç', {'C', 0x327}: 'Ç', {'n', 0x303}: 'ñ', {'N', 0x303}: 'Ñ',
		{'a', 0x303}: 'ã', {'o', 0x303}: 'õ', {'A', 0x30A}: 'Å', {'a', 0x30A}: 'å', {'y', 0x301}: 'ý', {'y', 0x308}: 'ÿ'}
	for k, v := range extra {
		composeTable[k] = v
	}
}

func composeAccents(s string) string {
	r := []rune(s)
	out := make([]rune, 0, len(r))
	for _, c := range r {
		if n := len(out); n > 0 && c >= 0x300 && c <= 0x36F {
			if comp, ok := composeTable[[2]rune{out[n-1], c}]; ok {
				out[n-1] = comp
				continue
			}
		}
		out = append(out, c)
	}
	return string(out)
}

type hfsRec struct {
	parent  uint32
	name    string
	typ     int
	id      uint32
	mtime   time.Time
	data    hfsFork
	deleted bool
}

func hfsTime(t uint32) time.Time {
	if t == 0 {
		return time.Time{}
	}
	return time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(t) * time.Second)
}

// parseCatalogRecord interpreta un record foglia del catalogo a partire da p.
func parseCatalogRecord(node []byte, p int) (*hfsRec, int) {
	if p+8 > len(node) {
		return nil, 0
	}
	kl := int(be16(node, p))
	if kl < 6 || kl > 516 || p+2+kl+2 > len(node) {
		return nil, 0
	}
	parent := be32(node, p+2)
	nl := int(be16(node, p+6))
	if 6+2*nl != kl {
		return nil, 0
	}
	name := hfsName(node[p+8:], nl)
	q := p + 2 + kl
	if q%2 == 1 {
		q++
	}
	if q+2 > len(node) {
		return nil, 0
	}
	r := &hfsRec{parent: parent, name: name, typ: int(be16(node, q))}
	switch r.typ {
	case 1:
		if q+88 > len(node) {
			return nil, 0
		}
		r.id = be32(node, q+8)
		r.mtime = hfsTime(be32(node, q+16))
		return r, q + 88 - p
	case 2:
		if q+248 > len(node) {
			return nil, 0
		}
		r.id = be32(node, q+8)
		r.mtime = hfsTime(be32(node, q+16))
		r.data = parseFork(node[q+88:])
		return r, q + 248 - p
	}
	return nil, 0
}

func (v *hfsVol) loadOverflow() {
	b := v.readFork(v.extFile, 0)
	if len(b) < 512 {
		return
	}
	ns := int(be16(b, 14+18))
	if ns < 512 || ns > 65536 {
		return
	}
	first := be32(b, 14+10)
	seen := map[uint32]bool{}
	for n := first; n != 0 && !seen[n] && int64(n+1)*int64(ns) <= int64(len(b)); {
		seen[n] = true
		node := b[int64(n)*int64(ns) : int64(n+1)*int64(ns)]
		if int8(node[8]) != -1 {
			break
		}
		cnt := int(be16(node, 10))
		for i := 0; i < cnt; i++ {
			o := int(be16(node, ns-2-2*i))
			if o+12+64 > ns {
				continue
			}
			if be16(node, o) != 10 || node[o+2] != 0 { // solo la parte dati
				continue
			}
			id := be32(node, o+4)
			for k := 0; k < 8; k++ {
				e := hfsExtent{be32(node, o+12+8*k), be32(node, o+16+8*k)}
				if e.count > 0 {
					v.overflow[id] = append(v.overflow[id], e)
				}
			}
		}
		n = be32(node, 0)
	}
}

func (v *hfsVol) allocated(b uint32) bool {
	return v.bitmap != nil && int(b/8) < len(v.bitmap) && v.bitmap[b/8]&(0x80>>(b%8)) != 0
}

func hfsScan(ctx *ScanCtx) (Allocator, error) {
	v, err := openHFS(ctx.d, ctx.part)
	if err != nil {
		return nil, err
	}
	ctx.clusterSize = v.bs
	v.loadOverflow()
	cat := v.readFork(v.catalog, 0)
	if len(cat) < 512 {
		return nil, errors.New("catalogo HFS+ non leggibile")
	}
	ns := int(be16(cat, 14+18))
	if ns < 512 || ns > 65536 {
		return nil, errors.New("catalogo HFS+ non valido")
	}
	nodes := len(cat) / ns
	folders := map[uint32][2]any{} // id -> (nome, genitore)
	var files []*hfsRec
	liveIDs := map[uint32]bool{}
	for n := 1; n < nodes; n++ {
		if n%256 == 0 {
			if ctx.cancelled() {
				return nil, errCancelled
			}
			ctx.progress(int64(n), int64(nodes))
		}
		node := cat[n*ns : (n+1)*ns]
		if int8(node[8]) != -1 { // solo nodi foglia
			continue
		}
		cnt := int(be16(node, 10))
		if cnt == 0 || cnt > ns/8 {
			continue
		}
		maxEnd := 14
		for i := 0; i < cnt; i++ {
			o := int(be16(node, ns-2-2*i))
			r, ln := parseCatalogRecord(node, o)
			if r == nil {
				continue
			}
			if o+ln > maxEnd {
				maxEnd = o + ln
			}
			switch r.typ {
			case 1:
				folders[r.id] = [2]any{r.name, r.parent}
			case 2:
				liveIDs[r.id] = true
				files = append(files, r)
			}
		}
		// record rimasti nello spazio libero del nodo (file cancellati)
		freeEnd := ns - 2*(cnt+1)
		for p := maxEnd; p+8 < freeEnd; p += 2 {
			r, ln := parseCatalogRecord(node[:freeEnd], p)
			if r == nil || r.typ != 2 {
				continue
			}
			r.deleted = true
			files = append(files, r)
			p += ln - 2
		}
	}
	var path func(id uint32, depth int) string
	path = func(id uint32, depth int) string {
		if id <= 2 || depth > 64 {
			return ""
		}
		f, ok := folders[id]
		if !ok {
			return "[Cartella sconosciuta]"
		}
		pp := path(f[1].(uint32), depth+1)
		if pp == "" {
			return f[0].(string)
		}
		return pp + "\\" + f[0].(string)
	}
	seen := map[uint32]bool{}
	for _, r := range files {
		if r.deleted && (liveIDs[r.id] || seen[r.id]) {
			continue
		}
		if r.deleted {
			seen[r.id] = true
		}
		if (!r.deleted && !ctx.includeExisting) || categoryOf(r.name) == "" || r.data.size <= 0 || strings.HasPrefix(r.name, "._") {
			continue
		}
		it := &Item{Name: r.name, Dir: path(r.parent, 0), Named: true, Source: "HFS+", Deleted: r.deleted, Size: r.data.size, Part: ctx.part.Index}
		it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(r.name), "."))
		it.Cat = categoryOf(r.name)
		it.setTime(r.mtime)
		it.runs = v.runs(r.data, v.overflow[r.id])
		var have int64
		for _, run := range it.runs {
			have += run.Len
		}
		if have < it.Size {
			continue
		}
		if !r.deleted {
			it.Status = StIntegro
		} else {
			var used, tot int64
			for _, e := range append(r.data.extents, v.overflow[r.id]...) {
				for b := e.start; b < e.start+e.count; b++ {
					tot++
					if v.allocated(b) {
						used++
					}
				}
			}
			it.Status = statusFromCounts(used, tot)
		}
		ctx.emit(it)
	}
	if v.bitmap == nil {
		return nil, nil
	}
	return func(abs int64) (bool, bool) {
		if abs < v.base {
			return false, false
		}
		b := (abs - v.base) / v.bs
		if b >= int64(v.total) {
			return false, false
		}
		return v.allocated(uint32(b)), true
	}, nil
}
