package main

import (
	"bytes"
	"fmt"
	"strings"
)

type Partition struct {
	Index  int    `json:"index"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	FS     string `json:"fs"`
	Lost   bool   `json:"lost,omitempty"`
	// per NTFS: offset del settore di avvio usato (primario o di riserva)
	bootOff int64
}

func (p Partition) String() string {
	return fmt.Sprintf("Partizione %d (%s, %s)", p.Index, fsLabel(p.FS), humanSize(p.Size))
}

func fsLabel(fs string) string {
	if fs == "" {
		return "file system non riconosciuto"
	}
	return fs
}

func isFATBoot(b []byte) bool {
	if len(b) < 512 || !(b[0] == 0xEB || b[0] == 0xE9) {
		return false
	}
	bps := le16(b, 11)
	spc := b[13]
	if bps != 512 && bps != 1024 && bps != 2048 && bps != 4096 {
		return false
	}
	if spc == 0 || spc&(spc-1) != 0 {
		return false
	}
	if le16(b, 14) == 0 || b[16] == 0 || b[16] > 4 {
		return false
	}
	if le16(b, 22) == 0 && le32(b, 36) == 0 {
		return false
	}
	return true
}

func detectFSAt(b []byte) string {
	if len(b) < 512 {
		return ""
	}
	if bytes.Equal(b[3:11], []byte("NTFS    ")) {
		return "NTFS"
	}
	if bytes.Equal(b[3:11], []byte("EXFAT   ")) {
		return "exFAT"
	}
	if isFATBoot(b) {
		f, err := parseFATBoot(b)
		if err == nil {
			return f.typ
		}
	}
	return ""
}

// detectAt1024 riconosce i file system con l'intestazione a 1024 byte
// dall'inizio (ext2/3/4 di Linux, HFS+ dei Mac).
func detectAt1024(sb []byte) string {
	if extSuperblockOK(sb) {
		switch {
		case le32(sb, 96)&0x40 != 0:
			return "ext4"
		case le32(sb, 92)&0x4 != 0:
			return "ext3"
		}
		return "ext2"
	}
	if (sb[0] == 'H' && sb[1] == '+' || sb[0] == 'H' && sb[1] == 'X') && be16(sb, 2) >= 4 {
		return "HFS+"
	}
	return ""
}

func detectPartition(d *Disk, off, size int64) Partition {
	p := Partition{Offset: off, Size: size, bootOff: off}
	b := d.bytes(off, 512)
	p.FS = detectFSAt(b)
	if p.FS == "" {
		p.FS = detectAt1024(d.bytes(off+1024, 1024))
	}
	if p.FS == "" && size > 4096 {
		// settore di avvio NTFS di riserva (ultimo settore della partizione)
		for _, back := range []int64{512, int64(d.SectorSize)} {
			bo := off + size - back
			bb := d.bytes(bo, 512)
			if bytes.Equal(bb[3:11], []byte("NTFS    ")) {
				p.FS = "NTFS"
				p.bootOff = bo
				break
			}
		}
	}
	return p
}

// findPartitions individua le partizioni di un disco fisico o di un volume.
func findPartitions(d *Disk, isVolume bool) []Partition {
	if isVolume {
		p := detectPartition(d, 0, d.Size)
		p.Index = 1
		return []Partition{p}
	}
	var parts []Partition
	s0 := d.bytes(0, 512)
	if fs := detectFSAt(s0); fs != "" || detectAt1024(d.bytes(1024, 1024)) != "" {
		// chiavetta senza tabella delle partizioni
		p := detectPartition(d, 0, d.Size)
		p.Index = 1
		return []Partition{p}
	}
	if s0[0] == 'E' && s0[1] == 'R' {
		if apm := parseAPM(d, s0); len(apm) > 0 {
			parts = apm
		}
	} else if s0[510] == 0x55 && s0[511] == 0xAA {
		gpt := false
		for i := 0; i < 4; i++ {
			e := s0[446+16*i:]
			if e[4] == 0xEE {
				gpt = true
			}
		}
		if gpt {
			parts = parseGPT(d)
		} else {
			parts = parseMBR(d, s0)
		}
	} else {
		parts = parseGPT(d)
	}
	var out []Partition
	for _, p := range parts {
		if p.Size <= 0 || p.Offset >= d.Size {
			continue
		}
		if p.Offset+p.Size > d.Size {
			p.Size = d.Size - p.Offset
		}
		q := detectPartition(d, p.Offset, p.Size)
		q.Index = len(out) + 1
		out = append(out, q)
	}
	return out
}

// parseAPM legge la mappa delle partizioni Apple (dischi Mac più vecchi, CD/DVD ibridi).
func parseAPM(d *Disk, s0 []byte) []Partition {
	bs := int64(be16(s0, 2))
	if bs < 512 || bs > 4096 {
		bs = 512
	}
	var parts []Partition
	for _, bsz := range []int64{bs, 512} {
		first := d.bytes(bsz, 512)
		if first[0] != 'P' || first[1] != 'M' {
			continue
		}
		n := int64(be32(first, 4))
		for i := int64(1); i <= n && i < 64; i++ {
			e := d.bytes(i*bsz, 512)
			if e[0] != 'P' || e[1] != 'M' {
				break
			}
			typ := strings.TrimRight(string(e[48:80]), "\x00")
			if typ == "Apple_partition_map" || typ == "Apple_Free" || typ == "Apple_Void" {
				continue
			}
			parts = append(parts, Partition{Offset: int64(be32(e, 8)) * bsz, Size: int64(be32(e, 12)) * bsz})
		}
		if len(parts) > 0 {
			return parts
		}
	}
	return nil
}

func parseMBR(d *Disk, s0 []byte) []Partition {
	var parts []Partition
	ss := int64(512)
	for i := 0; i < 4; i++ {
		e := s0[446+16*i:]
		typ := e[4]
		start := int64(le32(e, 8))
		count := int64(le32(e, 12))
		if typ == 0 || count == 0 {
			continue
		}
		if typ == 0x05 || typ == 0x0F || typ == 0x85 {
			parts = append(parts, parseEBR(d, start*ss)...)
			continue
		}
		parts = append(parts, Partition{Offset: start * ss, Size: count * ss})
	}
	return parts
}

func parseEBR(d *Disk, extStart int64) []Partition {
	var parts []Partition
	cur := extStart
	seen := map[int64]bool{}
	for i := 0; i < 64 && !seen[cur]; i++ {
		seen[cur] = true
		b := d.bytes(cur, 512)
		if b[510] != 0x55 || b[511] != 0xAA {
			break
		}
		e1 := b[446:]
		if e1[4] != 0 && le32(e1, 12) != 0 {
			parts = append(parts, Partition{Offset: cur + int64(le32(e1, 8))*512, Size: int64(le32(e1, 12)) * 512})
		}
		e2 := b[462:]
		if e2[4] == 0 || le32(e2, 8) == 0 {
			break
		}
		cur = extStart + int64(le32(e2, 8))*512
	}
	return parts
}

func parseGPT(d *Disk) []Partition {
	for _, lba := range []int64{int64(d.SectorSize), 512, 4096} {
		h := d.bytes(lba, 512)
		if !bytes.Equal(h[0:8], []byte("EFI PART")) {
			continue
		}
		entLBA := int64(le64(h, 72))
		num := int(le32(h, 80))
		esz := int(le32(h, 84))
		if esz < 128 || esz > 4096 || num <= 0 || num > 1024 {
			continue
		}
		tbl := d.bytes(entLBA*lba, num*esz)
		var parts []Partition
		zero := make([]byte, 16)
		for i := 0; i < num; i++ {
			e := tbl[i*esz:]
			if bytes.Equal(e[0:16], zero) {
				continue
			}
			first := int64(le64(e, 32))
			last := int64(le64(e, 40))
			if last < first {
				continue
			}
			parts = append(parts, Partition{Offset: first * lba, Size: (last - first + 1) * lba})
		}
		return parts
	}
	return nil
}

func humanSize(n int64) string {
	f := float64(n)
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}
