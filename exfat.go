package main

import (
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

type exfatVol struct {
	d        *Disk
	base     int64
	bps      int64
	cs       int64
	fatOff   int64
	heapOff  int64
	clusters uint32
	rootClus uint32
	fat      []uint32
	bitmap   []byte
}

func openExFAT(d *Disk, p Partition) (*exfatVol, error) {
	b := d.bytes(p.Offset, 512)
	if string(b[3:11]) != "EXFAT   " {
		return nil, errors.New("non exFAT")
	}
	v := &exfatVol{d: d, base: p.Offset}
	bs := b[108]
	cs := b[109]
	if bs < 9 || bs > 12 || int(bs)+int(cs) > 25 {
		return nil, errors.New("settore di avvio exFAT non valido")
	}
	v.bps = 1 << bs
	v.cs = v.bps << cs
	v.fatOff = v.base + int64(le32(b, 80))*v.bps
	fatLen := int64(le32(b, 84)) * v.bps
	v.heapOff = v.base + int64(le32(b, 88))*v.bps
	v.clusters = le32(b, 92)
	v.rootClus = le32(b, 96)
	n := int64(v.clusters) + 2
	if n*4 > fatLen {
		n = fatLen / 4
	}
	raw := d.bytes(v.fatOff, int(n*4))
	v.fat = make([]uint32, n)
	for i := int64(0); i < n; i++ {
		v.fat[i] = le32(raw, int(i)*4)
	}
	// bitmap di allocazione: voce 0x81 nella root
	root := v.readChain(v.rootClus, 0, false)
	for i := 0; i+32 <= len(root); i += 32 {
		if root[i] == 0x81 {
			fc := le32(root, i+20)
			ln := int64(le64(root, i+24))
			if ln > 0 && ln < 1<<28 {
				v.bitmap = v.readChain(fc, ln, true)
			}
			break
		}
	}
	return v, nil
}

func (v *exfatVol) validClus(c uint32) bool   { return c >= 2 && c < v.clusters+2 }
func (v *exfatVol) clusterOff(c uint32) int64 { return v.heapOff + int64(c-2)*v.cs }

func (v *exfatVol) allocated(c uint32) bool {
	return bitSet(v.bitmap, int64(c)-2)
}

// clustersFor restituisce i cluster di un flusso di dati.
func (v *exfatVol) clustersFor(first uint32, length int64, noFatChain bool) ([]uint32, bool) {
	n := (length + v.cs - 1) / v.cs
	if length == 0 {
		n = 1
	}
	if !v.validClus(first) || int64(first)-2+n > int64(v.clusters) && noFatChain {
		return nil, false
	}
	if !noFatChain {
		var out []uint32
		seen := map[uint32]bool{}
		c := first
		for v.validClus(c) && !seen[c] && int64(len(out)) < n {
			seen[c] = true
			out = append(out, c)
			if int(c) >= len(v.fat) {
				break
			}
			c = v.fat[c]
		}
		if int64(len(out)) == n || (length == 0 && len(out) > 0) {
			return out, true
		}
		// catena non valida (file cancellato): ipotizziamo cluster contigui
	}
	if int64(first)-2+n > int64(v.clusters) {
		return nil, false
	}
	out := make([]uint32, n)
	for i := range out {
		out[i] = first + uint32(i)
	}
	return out, true
}

func (v *exfatVol) runs(cl []uint32) []Run {
	var runs []Run
	for _, c := range cl {
		off := v.clusterOff(c)
		if k := len(runs); k > 0 && runs[k-1].Off+runs[k-1].Len == off {
			runs[k-1].Len += v.cs
		} else {
			runs = append(runs, Run{Off: off, Len: v.cs})
		}
	}
	return runs
}

func (v *exfatVol) readChain(first uint32, length int64, noFat bool) []byte {
	if length == 0 {
		// directory: segue la catena senza lunghezza nota
		var cl []uint32
		seen := map[uint32]bool{}
		c := first
		for v.validClus(c) && !seen[c] && len(cl) < 65536 {
			seen[c] = true
			cl = append(cl, c)
			if int(c) >= len(v.fat) {
				break
			}
			nx := v.fat[c]
			if nx >= 0xFFFFFFF7 || nx == 0 {
				break
			}
			c = nx
		}
		length = int64(len(cl)) * v.cs
		buf := make([]byte, length)
		newItemReader(v.d, &Item{Size: length, runs: v.runs(cl)}).ReadAt(buf, 0)
		return buf
	}
	cl, ok := v.clustersFor(first, length, noFat)
	if !ok {
		return nil
	}
	buf := make([]byte, length)
	newItemReader(v.d, &Item{Size: length, runs: v.runs(cl)}).ReadAt(buf, 0)
	return buf
}

func exfatTime(ts uint32) time.Time {
	return dosDateTime(uint16(ts>>16), uint16(ts&0xFFFF))
}

func exfatScan(ctx *ScanCtx) (Allocator, error) {
	v, err := openExFAT(ctx.d, ctx.part)
	if err != nil {
		return nil, err
	}
	ctx.clusterSize = v.cs
	ctx.exfatGeo = &exfatGeom{heap: v.heapOff, cs: v.cs}
	visited := map[uint32]bool{}
	var dirsDone int64
	var walk func(data []byte, path string, depth int, parentDeleted bool)
	walk = func(data []byte, path string, depth int, parentDeleted bool) {
		if depth > 32 || ctx.cancelled() {
			return
		}
		dirsDone++
		ctx.progress(dirsDone, dirsDone+1)
		for i := 0; i+32 <= len(data); i += 32 {
			t := data[i]
			if t == 0x00 {
				break
			}
			if t != 0x85 && t != 0x05 {
				continue
			}
			deleted := t == 0x05
			sec := int(data[i+1])
			if sec < 2 || sec > 18 || i+32*(sec+1) > len(data) {
				continue
			}
			attrs := le16(data, i+4)
			mtime := exfatTime(le32(data, i+12))
			st := data[i+32:]
			if st[0]&0x7F != 0x40 {
				continue
			}
			if !deleted && st[0] != 0xC0 {
				continue
			}
			flags := st[1]
			nameLen := int(st[3])
			first := le32(st, 20)
			dlen := int64(le64(st, 24))
			var u []uint16
			for k := 2; k <= sec && len(u) < nameLen; k++ {
				ne := data[i+32*k:]
				if ne[0]&0x7F != 0x41 {
					break
				}
				for j := 0; j < 15 && len(u) < nameLen; j++ {
					u = append(u, le16(ne, 2+2*j))
				}
			}
			name := string(utf16.Decode(u))
			if name == "" {
				continue
			}
			i += 32 * sec
			isDel := deleted || parentDeleted
			if attrs&0x10 != 0 {
				if !v.validClus(first) || visited[first] {
					continue
				}
				visited[first] = true
				var dd []byte
				if flags&0x02 != 0 || isDel {
					if dlen <= 0 || dlen > 64<<20 {
						dlen = v.cs
					}
					dd = v.readChain(first, dlen, flags&0x02 != 0 || isDel)
				} else {
					dd = v.readChain(first, 0, false)
				}
				sub := name
				if path != "" {
					sub = path + "\\" + name
				}
				walk(dd, sub, depth+1, isDel)
				continue
			}
			if !isDel && !ctx.includeExisting {
				continue
			}
			if categoryOf(name) == "" || dlen <= 0 {
				continue
			}
			cl, ok := v.clustersFor(first, dlen, flags&0x02 != 0)
			if !ok {
				continue
			}
			it := &Item{Name: name, Dir: path, Named: true, Source: "exFAT", Deleted: isDel, Size: dlen, Part: ctx.part.Index}
			it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
			it.Cat = categoryOf(name)
			it.setTime(mtime)
			it.runs = v.runs(cl)
			if !isDel {
				it.Status = StIntegro
			} else if v.bitmap != nil {
				var used int64
				for _, c := range cl {
					if v.allocated(c) {
						used++
					}
				}
				it.Status = statusFromCounts(used, int64(len(cl)))
				if used > 0 && used < int64(len(cl)) && flags&0x02 != 0 {
					var alt []uint32
					for c := first; v.validClus(c) && len(alt) < len(cl); c++ {
						if !v.allocated(c) {
							alt = append(alt, c)
						}
					}
					if len(alt) == len(cl) {
						it.altRuns = append(it.altRuns, v.runs(alt))
					}
				}
			} else {
				it.Status = StVerificare
			}
			ctx.emit(it)
		}
	}
	root := v.readChain(v.rootClus, 0, false)
	visited[v.rootClus] = true
	walk(root, "", 0, false)
	if ctx.cancelled() {
		return nil, errCancelled
	}
	if v.bitmap == nil {
		return nil, nil
	}
	return func(abs int64) (bool, bool) {
		if abs < v.base {
			return false, false
		}
		if abs < v.heapOff {
			return true, true
		}
		c := uint32((abs-v.heapOff)/v.cs) + 2
		if !v.validClus(c) {
			return false, false
		}
		return v.allocated(c), true
	}, nil
}
