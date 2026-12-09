package main

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"strings"
	"time"
)

// File system Linux ext2/ext3/ext4 (dischi di NAS, Raspberry Pi, Linux).
// I file esistenti si leggono dalla struttura; per quelli cancellati il
// nome resta nelle directory, mentre la posizione dei dati si cerca nelle
// copie dei metadati conservate nel journal.

type extVol struct {
	d          *Disk
	base       int64
	bs         int64
	ipg        uint32
	bpg        uint32
	inodeSize  int64
	inodes     uint32
	blocks     uint64
	firstData  uint32
	descSize   int64
	is64       bool
	filetype   bool
	groups     []extGroup
	bitmapRead map[uint32][]byte
	journal    map[uint64][]int64 // blocco del file system -> copie nel journal (posizioni assolute)
}

type extGroup struct {
	blockBitmap uint64
	inodeTable  uint64
}

func extSuperblockOK(sb []byte) bool {
	return len(sb) >= 1024 && le16(sb, 56) == 0xEF53 && le32(sb, 24) <= 6
}

func openExt(d *Disk, p Partition) (*extVol, error) {
	sb := d.bytes(p.Offset+1024, 1024)
	if !extSuperblockOK(sb) {
		return nil, errors.New("superblocco ext non valido")
	}
	v := &extVol{d: d, base: p.Offset, bitmapRead: map[uint32][]byte{}}
	v.bs = 1024 << le32(sb, 24)
	v.inodes = le32(sb, 0)
	v.blocks = uint64(le32(sb, 4))
	v.firstData = le32(sb, 20)
	v.bpg = le32(sb, 32)
	v.ipg = le32(sb, 40)
	v.inodeSize = 128
	if le32(sb, 76) >= 1 {
		v.inodeSize = int64(le16(sb, 88))
	}
	inc := le32(sb, 96)
	v.filetype = inc&0x2 != 0
	v.is64 = inc&0x80 != 0
	v.descSize = 32
	if v.is64 {
		v.blocks |= uint64(le32(sb, 336)) << 32
		if ds := int64(le16(sb, 254)); ds >= 64 {
			v.descSize = ds
		}
	}
	if v.bpg == 0 || v.ipg == 0 || v.inodeSize < 128 {
		return nil, errors.New("parametri ext non validi")
	}
	ng := (v.blocks - uint64(v.firstData) + uint64(v.bpg) - 1) / uint64(v.bpg)
	if ng == 0 || ng > 1<<22 {
		return nil, errors.New("numero di gruppi non valido")
	}
	gdt := d.bytes(v.base+int64(v.firstData+1)*v.bs, int(int64(ng)*v.descSize))
	for i := uint64(0); i < ng; i++ {
		g := gdt[int64(i)*v.descSize:]
		eg := extGroup{blockBitmap: uint64(le32(g, 0)), inodeTable: uint64(le32(g, 8))}
		if v.is64 && v.descSize >= 64 {
			eg.blockBitmap |= uint64(le32(g, 0x20)) << 32
			eg.inodeTable |= uint64(le32(g, 0x28)) << 32
		}
		v.groups = append(v.groups, eg)
	}
	return v, nil
}

func (v *extVol) inodeOffset(n uint32) (int64, uint64) {
	g := (n - 1) / v.ipg
	idx := int64((n - 1) % v.ipg)
	if int(g) >= len(v.groups) {
		return -1, 0
	}
	off := int64(v.groups[g].inodeTable)*v.bs + idx*v.inodeSize
	return v.base + off, uint64(off / v.bs)
}

func (v *extVol) inode(n uint32) []byte {
	off, _ := v.inodeOffset(n)
	if off < 0 {
		return nil
	}
	return v.d.bytes(off, int(v.inodeSize))
}

func (v *extVol) blockUsed(b uint64) bool {
	if b < uint64(v.firstData) {
		return true
	}
	g := uint32((b - uint64(v.firstData)) / uint64(v.bpg))
	if int(g) >= len(v.groups) {
		return false
	}
	bm, ok := v.bitmapRead[g]
	if !ok {
		bm = v.d.bytes(v.base+int64(v.groups[g].blockBitmap)*v.bs, int(v.bs))
		v.bitmapRead[g] = bm
	}
	return bitSet(bm, int64((b-uint64(v.firstData))%uint64(v.bpg)))
}

// extents restituisce i tratti di dati di un inode (estensioni o blocchi diretti).
func (v *extVol) runsOf(ino []byte) ([]Run, bool) {
	flags := le32(ino, 32)
	blk := ino[40:100]
	if flags&0x10000000 != 0 { // dati in linea nell'inode
		return nil, false
	}
	if flags&0x80000 != 0 {
		var runs []Run
		ok := v.walkExtents(blk, 0, &runs)
		return runs, ok && len(runs) > 0
	}
	// ext2/ext3: puntatori a blocchi
	var runs []Run
	add := func(b uint32) {
		if b == 0 {
			runs = append(runs, Run{-1, v.bs})
			return
		}
		off := v.base + int64(b)*v.bs
		if k := len(runs); k > 0 && runs[k-1].Off >= 0 && runs[k-1].Off+runs[k-1].Len == off {
			runs[k-1].Len += v.bs
		} else {
			runs = append(runs, Run{off, v.bs})
		}
	}
	for i := 0; i < 12; i++ {
		add(le32(blk, i*4))
	}
	var ind func(b uint32, level int)
	ind = func(b uint32, level int) {
		if b == 0 || uint64(b) >= v.blocks {
			return
		}
		data := v.d.bytes(v.base+int64(b)*v.bs, int(v.bs))
		for i := 0; i+4 <= len(data); i += 4 {
			x := le32(data, i)
			if level == 1 {
				if x == 0 {
					return
				}
				add(x)
			} else {
				ind(x, level-1)
			}
		}
	}
	ind(le32(blk, 48), 1)
	ind(le32(blk, 52), 2)
	ind(le32(blk, 56), 3)
	for len(runs) > 0 && runs[len(runs)-1].Off < 0 {
		runs = runs[:len(runs)-1]
	}
	return runs, len(runs) > 0
}

func (v *extVol) walkExtents(node []byte, depth int, runs *[]Run) bool {
	if len(node) < 12 || le16(node, 0) != 0xF30A || depth > 5 {
		return false
	}
	n := int(le16(node, 2))
	d := le16(node, 6)
	if n == 0 {
		return false
	}
	for i := 0; i < n && 12+12*i+12 <= len(node); i++ {
		e := node[12+12*i:]
		if d == 0 {
			ln := int64(le16(e, 4))
			if ln > 32768 {
				ln -= 32768
			}
			start := uint64(le16(e, 6))<<32 | uint64(le32(e, 8))
			if start+uint64(ln) > v.blocks || ln == 0 {
				return false
			}
			lblk := int64(le32(e, 0))
			var have int64
			for _, r := range *runs {
				have += r.Len
			}
			if gap := lblk*v.bs - have; gap > 0 {
				*runs = append(*runs, Run{-1, gap}) // zona non allocata (sparse)
			}
			*runs = append(*runs, Run{v.base + int64(start)*v.bs, ln * v.bs})
		} else {
			leaf := uint64(le16(e, 8))<<32 | uint64(le32(e, 4))
			if leaf >= v.blocks {
				return false
			}
			child := v.d.bytes(v.base+int64(leaf)*v.bs, int(v.bs))
			if !v.walkExtents(child, depth+1, runs) {
				return false
			}
		}
	}
	return true
}

func extSize(ino []byte) int64 {
	return int64(le32(ino, 4)) | int64(le32(ino, 108))<<32
}

type extDirent struct {
	ino     uint32
	name    string
	typ     byte
	deleted bool
}

// parseExtDir legge le voci di una directory, comprese quelle cancellate
// rimaste nello spazio libero tra una voce e l'altra.
func (v *extVol) parseExtDir(data []byte) []extDirent {
	var out []extDirent
	valid := func(p int, slack bool) (extDirent, int, bool) {
		if p+8 > len(data) {
			return extDirent{}, 0, false
		}
		ino := le32(data, p)
		rl := int(le16(data, p+4))
		nl := int(data[p+6])
		typ := data[p+7]
		if !v.filetype {
			nl = int(le16(data, p+6))
			typ = 0
		}
		if rl < 8 || rl%4 != 0 || p+rl > len(data) || nl == 0 || 8+nl > rl && !slack || p+8+nl > len(data) {
			return extDirent{}, 0, false
		}
		if ino == 0 || ino > v.inodes || typ > 7 {
			return extDirent{}, rl, false
		}
		name := string(data[p+8 : p+8+nl])
		for _, c := range name {
			if c < 0x20 || c == '/' {
				return extDirent{}, rl, false
			}
		}
		return extDirent{ino: ino, name: name, typ: typ}, rl, true
	}
	for p := 0; p+8 <= len(data); {
		e, rl, ok := valid(p, false)
		if rl == 0 {
			break
		}
		if ok && e.name != "." && e.name != ".." {
			out = append(out, e)
		}
		// voci cancellate nello spazio in eccesso di questa voce
		nl := int(data[p+6])
		used := (8 + nl + 3) &^ 3
		for q := p + used; q+12 <= p+rl; q += 4 {
			if de, _, ok := valid(q, true); ok && de.name != "." && de.name != ".." {
				de.deleted = true
				out = append(out, de)
				q += (8+len(de.name)+3)&^3 - 4
			}
		}
		p += rl
	}
	return out
}

func (v *extVol) readAll(runs []Run, size int64) []byte {
	if size > 64<<20 {
		size = 64 << 20
	}
	b := make([]byte, size)
	newItemReader(v.d, &Item{Size: size, runs: runs}).ReadAt(b, 0)
	return b
}

// loadJournal individua le copie dei blocchi di metadati nel journal.
func (v *extVol) loadJournal(sb []byte) {
	v.journal = map[uint64][]int64{}
	jino := le32(sb, 224)
	if le32(sb, 92)&0x4 == 0 || jino == 0 {
		return
	}
	ji := v.inode(jino)
	if ji == nil {
		return
	}
	runs, ok := v.runsOf(ji)
	if !ok {
		return
	}
	jsize := extSize(ji)
	jr := newItemReader(v.d, &Item{Size: jsize, runs: runs})
	hdr := make([]byte, 1024)
	jr.ReadAt(hdr, 0)
	if binary.BigEndian.Uint32(hdr) != 0xC03B3998 {
		return
	}
	jbs := int64(binary.BigEndian.Uint32(hdr[12:]))
	maxlen := int64(binary.BigEndian.Uint32(hdr[16:]))
	incompat := binary.BigEndian.Uint32(hdr[40:])
	if jbs != v.bs || maxlen*jbs > jsize+jbs {
		return
	}
	csum3 := incompat&0x10 != 0
	is64 := incompat&0x2 != 0
	tagSize := 12
	if incompat&0x8 != 0 {
		tagSize += 2
	}
	if !is64 {
		tagSize -= 4
	}
	if csum3 {
		tagSize = 16
	}
	// posizione assoluta del blocco i del journal
	phys := func(i int64) int64 {
		off := i * jbs
		var base int64
		for _, r := range runs {
			if off < base+r.Len {
				if r.Off < 0 {
					return -1
				}
				return r.Off + off - base
			}
			base += r.Len
		}
		return -1
	}
	blk := make([]byte, jbs)
	for i := int64(1); i < maxlen; i++ {
		p := phys(i)
		if p < 0 {
			continue
		}
		v.d.ReadAt(blk[:12], p)
		if binary.BigEndian.Uint32(blk) != 0xC03B3998 || binary.BigEndian.Uint32(blk[4:]) != 1 {
			continue
		}
		v.d.ReadAt(blk, p)
		pos := 12
		k := int64(0)
		for pos+tagSize <= len(blk) {
			t := blk[pos:]
			var nr uint64
			var flags uint32
			if csum3 {
				nr = uint64(binary.BigEndian.Uint32(t))
				flags = binary.BigEndian.Uint32(t[4:])
				if is64 {
					nr |= uint64(binary.BigEndian.Uint32(t[8:])) << 32
				}
			} else {
				nr = uint64(binary.BigEndian.Uint32(t))
				flags = uint32(binary.BigEndian.Uint16(t[6:]))
				if is64 {
					nr |= uint64(binary.BigEndian.Uint32(t[8:])) << 32
				}
			}
			k++
			if flags&1 == 0 { // i blocchi "escaped" non sono copie fedeli
				first := int64(binary.BigEndian.Uint32(hdr[20:]))
				jb := i + k
				if jb >= maxlen && maxlen > first {
					jb = first + (jb-first)%(maxlen-first)
				}
				if dp := phys(jb); dp >= 0 {
					v.journal[nr] = append(v.journal[nr], dp)
				}
			}
			pos += tagSize
			if flags&2 == 0 {
				pos += 16
			}
			if flags&8 != 0 {
				break
			}
		}
		i += k
	}
}

// oldInode cerca nel journal una versione precedente dell'inode con i dati.
func (v *extVol) oldInode(n uint32) []byte {
	off, blk := v.inodeOffset(n)
	if off < 0 {
		return nil
	}
	inBlk := (off - v.base) % v.bs
	copies := v.journal[blk]
	for i := len(copies) - 1; i >= 0; i-- {
		ino := v.d.bytes(copies[i]+inBlk, int(v.inodeSize))
		if le16(ino, 26) == 0 || le32(ino, 20) != 0 || extSize(ino) == 0 {
			continue
		}
		if _, ok := v.runsOf(ino); ok {
			return ino
		}
	}
	return nil
}

func extScan(ctx *ScanCtx) (Allocator, error) {
	v, err := openExt(ctx.d, ctx.part)
	if err != nil {
		return nil, err
	}
	sb := ctx.d.bytes(ctx.part.Offset+1024, 1024)
	ctx.clusterSize = v.bs
	ctx.phase("Lettura del journal ext…")
	v.loadJournal(sb)
	src := ctx.part.FS
	visited := map[uint32]bool{}
	var dirsDone int64
	var walk func(ino uint32, path string, depth int, deleted bool)
	walk = func(dino uint32, path string, depth int, deleted bool) {
		if depth > 40 || visited[dino] || ctx.cancelled() {
			return
		}
		visited[dino] = true
		di := v.inode(dino)
		if deleted {
			di = v.oldInode(dino)
		}
		if di == nil || le16(di, 0)&0xF000 != 0x4000 {
			return
		}
		runs, ok := v.runsOf(di)
		if !ok {
			return
		}
		dirsDone++
		ctx.progress(dirsDone, dirsDone+1)
		entries := v.parseExtDir(v.readAll(runs, extSize(di)))
		// versioni precedenti dei blocchi della directory conservate nel journal:
		// i kernel Linux recenti cancellano il nome dalla directory, ma non dal journal
		have := map[string]bool{}
		for _, e := range entries {
			have[e.name] = true
		}
		for _, r := range runs {
			if r.Off < 0 {
				continue
			}
			b0 := uint64((r.Off - v.base) / v.bs)
			for b := b0; b < b0+uint64(r.Len/v.bs); b++ {
				for _, cp := range v.journal[b] {
					for _, e := range v.parseExtDir(v.d.bytes(cp, int(v.bs))) {
						if !have[e.name] {
							have[e.name] = true
							e.deleted = true
							entries = append(entries, e)
						}
					}
				}
			}
		}
		for _, e := range entries {
			isDel := e.deleted || deleted
			cur := v.inode(e.ino)
			isDir := e.typ == 2 || (e.typ == 0 && cur != nil && le16(cur, 0)&0xF000 == 0x4000)
			sub := e.name
			if path != "" {
				sub = path + "\\" + e.name
			}
			if isDir {
				walk(e.ino, sub, depth+1, isDel || (cur != nil && le16(cur, 26) == 0))
				continue
			}
			if e.typ != 0 && e.typ != 1 {
				continue
			}
			if categoryOf(e.name) == "" {
				continue
			}
			ino := cur
			stillUsed := ino != nil && le16(ino, 26) > 0 && le32(ino, 20) == 0
			if isDel || !stillUsed {
				isDel = true
				if !stillUsed {
					ino = v.oldInode(e.ino)
				} else {
					ino = nil // inode riutilizzato da un altro file
				}
			}
			if !isDel && !ctx.includeExisting {
				continue
			}
			it := &Item{Name: e.name, Dir: path, Named: true, Source: src, Deleted: isDel, Part: ctx.part.Index}
			it.Ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(e.name), "."))
			it.Cat = categoryOf(e.name)
			if ino == nil {
				continue // posizione dei dati non più disponibile
			}
			it.Size = extSize(ino)
			it.setTime(time.Unix(int64(le32(ino, 16)), 0))
			r, ok := v.runsOf(ino)
			if !ok || it.Size <= 0 {
				continue
			}
			it.runs = r
			if !isDel {
				it.Status = StIntegro
			} else {
				var used, tot int64
				for _, run := range r {
					if run.Off < 0 {
						continue
					}
					b0 := uint64((run.Off - v.base) / v.bs)
					for b := b0; b < b0+uint64(run.Len/v.bs); b++ {
						tot++
						if v.blockUsed(b) {
							used++
						}
					}
				}
				it.Status = statusFromCounts(used, tot)
				it.Note = "posizione ritrovata nel journal"
			}
			ctx.emit(it)
		}
	}
	walk(2, "", 0, false)
	if ctx.cancelled() {
		return nil, errCancelled
	}
	return func(abs int64) (bool, bool) {
		if abs < v.base {
			return false, false
		}
		b := uint64((abs - v.base) / v.bs)
		if b >= v.blocks {
			return false, false
		}
		return v.blockUsed(b), true
	}, nil
}
