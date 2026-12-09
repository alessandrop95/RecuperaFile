package main

import (
	"bytes"
	"hash/crc32"
)

// Formati aggiuntivi della scansione profonda (versione 2).

var (
	sevenZMagic = []byte{'7', 'z', 0xBC, 0xAF, 0x27, 0x1C}
	rar5Magic   = []byte("Rar!\x1a\x07\x01\x00")
	rar4Magic   = []byte("Rar!\x1a\x07\x00")
	insta360    = []byte("8db42d694ccc418790edff439fe026bf")
)

func carveAt2(d *Disk, off int64, head []byte) *carveHit {
	if len(head) < 400 {
		return nil
	}
	limit := d.Size - off
	switch {
	case bytes.HasPrefix(head, sevenZMagic):
		return carve7z(head, limit)
	case bytes.HasPrefix(head, rar5Magic):
		return carveRAR5(d, off, limit)
	case bytes.HasPrefix(head, rar4Magic):
		return carveRAR4(d, off, limit)
	case bytes.HasPrefix(head, []byte("ID3")):
		return carveMP3(d, off, limit, head)
	case bytes.HasPrefix(head, []byte("OggS")):
		return carveOGG(d, off, limit, head)
	case bytes.HasPrefix(head, []byte("fLaC")):
		return carveFLAC(d, off, limit)
	case bytes.HasPrefix(head, []byte("FUJIFILMCCD-RAW ")):
		return carveRAF(head, limit)
	case bytes.HasPrefix(head, []byte("8BPS")):
		return carvePSD(d, off, limit, head)
	case head[4] == 0x47 && head[196] == 0x47 && head[388] == 0x47:
		return carveTS(d, off, limit, 192, 4)
	case head[0] == 0x47 && head[188] == 0x47 && head[376] == 0x47:
		return carveTS(d, off, limit, 188, 0)
	}
	return nil
}

func quickSig2(h []byte) bool {
	if len(h) < 400 {
		return false
	}
	switch h[0] {
	case '7':
		return h[1] == 'z' && h[2] == 0xBC
	case 'I':
		return h[1] == 'D' && h[2] == '3'
	case 'O':
		return h[1] == 'g' && h[2] == 'g' && h[3] == 'S'
	case 'f':
		return h[1] == 'L' && h[2] == 'a' && h[3] == 'C'
	case 'F':
		return h[1] == 'U' && h[2] == 'J' && h[3] == 'I'
	case '8':
		return h[1] == 'B' && h[2] == 'P' && h[3] == 'S'
	case 0x47:
		if h[188] == 0x47 && h[376] == 0x47 {
			return true
		}
	}
	if h[0] == 'R' && h[1] == 'a' && h[2] == 'r' && h[3] == '!' {
		return true
	}
	return len(h) >= 400 && h[4] == 0x47 && h[196] == 0x47 && h[388] == 0x47
}

func carve7z(head []byte, limit int64) *carveHit {
	if crc32.ChecksumIEEE(head[12:32]) != le32(head, 8) {
		return nil
	}
	size := 32 + int64(le64(head, 12)) + int64(le64(head, 20))
	if size <= 32 || size > limit {
		return nil
	}
	return &carveHit{ext: "7z", cat: CatAltro, size: size, confident: true}
}

func readVintLE(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7F) << (7 * uint(i))
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}
	return 0, 0
}

func carveRAR5(d *Disk, off, limit int64) *carveHit {
	pos := int64(8)
	w := newWindow(d, off)
	for i := 0; i < 1000000 && pos+7 < limit; i++ {
		h := w.get(pos, 32)
		hs, n := readVintLE(h[4:])
		if n == 0 || hs == 0 || hs > 2<<20 {
			return nil
		}
		hdr := w.get(pos+4+int64(n), int(hs))
		if crc32.ChecksumIEEE(append(append([]byte(nil), h[4:4+n]...), hdr...)) != le32(h, 0) {
			return nil
		}
		typ, a := readVintLE(hdr)
		flags, b := readVintLE(hdr[a:])
		p := a + b
		var dataSize uint64
		if flags&1 != 0 {
			_, c := readVintLE(hdr[p:])
			p += c
		}
		if flags&2 != 0 {
			dataSize, _ = readVintLE(hdr[p:])
		}
		pos += 4 + int64(n) + int64(hs) + int64(dataSize)
		if typ == 5 { // fine archivio
			if pos > limit {
				return nil
			}
			return &carveHit{ext: "rar", cat: CatAltro, size: pos, confident: true}
		}
	}
	return nil
}

func carveRAR4(d *Disk, off, limit int64) *carveHit {
	pos := int64(7)
	w := newWindow(d, off)
	for i := 0; i < 1000000 && pos+7 < limit; i++ {
		h := w.get(pos, 40)
		typ := h[2]
		flags := le16(h, 3)
		size := int64(le16(h, 5))
		if size < 7 || typ < 0x72 || typ > 0x7B {
			return nil
		}
		if flags&0x8000 != 0 || typ == 0x74 {
			size += int64(le32(h, 7))
			if typ == 0x74 && flags&0x100 != 0 {
				size += int64(le32(h, 32)) << 32 // HIGH_PACK_SIZE
			}
		}
		pos += size
		if typ == 0x7B {
			if pos > limit {
				return nil
			}
			return &carveHit{ext: "rar", cat: CatAltro, size: pos, confident: true}
		}
	}
	return nil
}

var mp3Bitrates = [2][3][16]int{
	{ // MPEG-1: layer I, II, III
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448, 0},
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0},
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0},
	},
	{ // MPEG-2/2.5
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
	},
}
var mp3Rates = [4][3]int{{11025, 12000, 8000}, {0, 0, 0}, {22050, 24000, 16000}, {44100, 48000, 32000}}

func mp3FrameLen(h []byte) int {
	if h[0] != 0xFF || h[1]&0xE0 != 0xE0 {
		return 0
	}
	ver := int(h[1]>>3) & 3
	layer := int(h[1]>>1) & 3
	br := int(h[2] >> 4)
	sr := int(h[2]>>2) & 3
	pad := int(h[2]>>1) & 1
	if ver == 1 || layer == 0 || br == 0 || br == 15 || sr == 3 {
		return 0
	}
	li := 3 - layer // 0=I 1=II 2=III
	vi := 0
	if ver != 3 {
		vi = 1
	}
	bitrate := mp3Bitrates[vi][li][br] * 1000
	rate := mp3Rates[ver][sr]
	if rate == 0 {
		return 0
	}
	switch {
	case li == 0:
		return (12*bitrate/rate + pad) * 4
	case li == 2 && vi == 1:
		return 72*bitrate/rate + pad
	}
	return 144*bitrate/rate + pad
}

func carveMP3(d *Disk, off, limit int64, head []byte) *carveHit {
	if head[3] < 2 || head[3] > 4 {
		return nil
	}
	tag := int64(head[6]&0x7F)<<21 | int64(head[7]&0x7F)<<14 | int64(head[8]&0x7F)<<7 | int64(head[9]&0x7F)
	pos := 10 + tag
	if head[5]&0x10 != 0 {
		pos += 10
	}
	w := newWindow(d, off)
	// eventuale riempimento dopo il tag
	for k := 0; k < 4096 && pos < limit && w.get(pos, 1)[0] == 0; k++ {
		pos++
	}
	frames := 0
	for pos+4 <= limit && pos < 512<<20 {
		n := mp3FrameLen(w.get(pos, 4))
		if n <= 0 {
			break
		}
		pos += int64(n)
		frames++
	}
	if frames < 8 {
		return nil
	}
	if pos > limit {
		pos = limit
	}
	if bytes.HasPrefix(w.get(pos, 3), []byte("TAG")) {
		pos += 128
	}
	return &carveHit{ext: "mp3", cat: CatAltro, size: pos, confident: true}
}

func carveOGG(d *Disk, off, limit int64, head []byte) *carveHit {
	if head[4] != 0 || head[5]&0x02 == 0 { // la prima pagina ha il flag BOS
		return nil
	}
	serial := le32(head, 14)
	ext, cat := "ogg", CatAltro
	body := head[27+int(head[26]):]
	switch {
	case bytes.HasPrefix(body, []byte("OpusHead")):
		ext = "opus"
	case bytes.HasPrefix(body, []byte("\x80theora")):
		ext, cat = "ogv", CatVideo
	}
	w := newWindow(d, off)
	pos := int64(0)
	for pos+27 <= limit {
		h := w.get(pos, 27+255)
		if !bytes.HasPrefix(h, []byte("OggS")) {
			break
		}
		nseg := int(h[26])
		sz := int64(27 + nseg)
		for i := 0; i < nseg; i++ {
			sz += int64(h[27+i])
		}
		eos := h[5]&0x04 != 0 && le32(h, 14) == serial
		pos += sz
		if eos {
			return &carveHit{ext: ext, cat: cat, size: pos, confident: true}
		}
	}
	if pos < 8192 {
		return nil
	}
	return &carveHit{ext: ext, cat: cat, size: pos, truncated: true}
}

func flacCRC8(b []byte) byte {
	var c byte
	for _, x := range b {
		c ^= x
		for i := 0; i < 8; i++ {
			if c&0x80 != 0 {
				c = c<<1 ^ 0x07
			} else {
				c <<= 1
			}
		}
	}
	return c
}

func flacCRC16(b []byte) uint16 {
	var c uint16
	for _, x := range b {
		c ^= uint16(x) << 8
		for i := 0; i < 8; i++ {
			if c&0x8000 != 0 {
				c = c<<1 ^ 0x8005
			} else {
				c <<= 1
			}
		}
	}
	return c
}

// flacHeader verifica l'intestazione di un frame e ne restituisce la durata in campioni.
func flacHeader(b []byte, streamBlock int) (int, bool) {
	if len(b) < 16 || b[0] != 0xFF || b[1]&0xFE != 0xF8 {
		return 0, false
	}
	bsCode := b[2] >> 4
	srCode := b[2] & 0x0F
	if bsCode == 0 || srCode == 0x0F || b[3]&1 != 0 {
		return 0, false
	}
	p := 4
	// numero del frame in codifica tipo UTF-8
	c := b[p]
	n := 0
	for c&0x80 != 0 {
		n++
		c <<= 1
	}
	if n == 1 || n > 7 {
		return 0, false
	}
	if n == 0 {
		n = 1
	}
	p += n
	bs := 0
	switch {
	case bsCode == 1:
		bs = 192
	case bsCode >= 2 && bsCode <= 5:
		bs = 576 << (bsCode - 2)
	case bsCode == 6:
		bs = int(b[p]) + 1
		p++
	case bsCode == 7:
		bs = int(b[p])<<8 | int(b[p+1]) + 1
		p += 2
	default:
		bs = 256 << (bsCode - 8)
	}
	if srCode == 12 {
		p++
	} else if srCode == 13 || srCode == 14 {
		p += 2
	}
	if p >= len(b) || flacCRC8(b[:p]) != b[p] {
		return 0, false
	}
	return bs, true
}

func carveFLAC(d *Disk, off, limit int64) *carveHit {
	w := newWindow(d, off)
	pos := int64(4)
	var total int64
	minFrame, maxFrame := int64(16), int64(1<<20)
	for i := 0; i < 128; i++ {
		h := w.get(pos, 4)
		ln := int64(h[1])<<16 | int64(h[2])<<8 | int64(h[3])
		if h[0]&0x7F == 0 && ln >= 34 { // STREAMINFO
			si := w.get(pos+4, 34)
			if v := int64(si[4])<<16 | int64(si[5])<<8 | int64(si[6]); v > 0 {
				minFrame = v
			}
			if v := int64(si[7])<<16 | int64(si[8])<<8 | int64(si[9]); v > 0 {
				maxFrame = v
			}
			total = int64(si[13]&0x0F)<<32 | int64(be32(si, 14))
		}
		pos += 4 + ln
		if h[0]&0x80 != 0 {
			break
		}
	}
	if total == 0 {
		return nil
	}
	var samples int64
	frames := 0
	for pos < limit && samples < total {
		bs, ok := flacHeader(w.get(pos, 16), 0)
		if !ok {
			break
		}
		last := samples+int64(bs) >= total
		// fine del frame: punto in cui il CRC-16 del frame torna a zero e
		// (se non è l'ultimo) inizia un'intestazione valida
		end := int64(-1)
		buf := w.get(pos, int(maxFrame+16))
		crc := uint16(0)
		for k := int64(0); k < int64(len(buf)); k++ {
			crc ^= uint16(buf[k]) << 8
			for b := 0; b < 8; b++ {
				if crc&0x8000 != 0 {
					crc = crc<<1 ^ 0x8005
				} else {
					crc <<= 1
				}
			}
			if crc != 0 || k+1 < minFrame {
				continue
			}
			if last {
				end = pos + k + 1
				break
			}
			if _, ok := flacHeader(w.get(pos+k+1, 16), 0); ok {
				end = pos + k + 1
				break
			}
		}
		if end < 0 {
			break
		}
		samples += int64(bs)
		frames++
		pos = end
	}
	if frames == 0 {
		return nil
	}
	if samples >= total {
		return &carveHit{ext: "flac", cat: CatAltro, size: pos, confident: true}
	}
	return &carveHit{ext: "flac", cat: CatAltro, size: pos, truncated: true}
}

func carveRAF(head []byte, limit int64) *carveHit {
	end := int64(0)
	for _, o := range []int{84, 92, 100} {
		a := int64(be32(head, o))
		l := int64(be32(head, o+4))
		if a+l > end {
			end = a + l
		}
	}
	if end < 4096 || end > limit || end > 300<<20 {
		return nil
	}
	return &carveHit{ext: "raf", cat: CatFoto, size: end, confident: true}
}

func carvePSD(d *Disk, off, limit int64, head []byte) *carveHit {
	ver := be16(head, 4)
	if ver != 1 && ver != 2 {
		return nil
	}
	ch := int64(be16(head, 12))
	h := int64(be32(head, 14))
	wd := int64(be32(head, 18))
	depth := int64(be16(head, 22))
	if ch < 1 || ch > 56 || h < 1 || wd < 1 || h > 300000 || wd > 300000 || (depth != 1 && depth != 8 && depth != 16 && depth != 32) {
		return nil
	}
	w := newWindow(d, off)
	pos := int64(26)
	pos += 4 + int64(be32(w.get(pos, 4), 0)) // dati modalità colore
	pos += 4 + int64(be32(w.get(pos, 4), 0)) // risorse immagine
	if ver == 1 {
		pos += 4 + int64(be32(w.get(pos, 4), 0)) // livelli e maschere
	} else {
		pos += 8 + int64(be64(w.get(pos, 8), 0))
	}
	if pos > limit {
		return nil
	}
	comp := be16(w.get(pos, 2), 0)
	pos += 2
	switch comp {
	case 0:
		pos += ch * h * ((wd*depth + 7) / 8)
	case 1:
		rows := ch * h
		cw := int64(2)
		if ver == 2 {
			cw = 4
		}
		if rows*cw > 64<<20 {
			return nil
		}
		tbl := w.get(pos, int(rows*cw))
		pos += rows * cw
		for i := int64(0); i < rows; i++ {
			if cw == 2 {
				pos += int64(be16(tbl, int(i*2)))
			} else {
				pos += int64(be32(tbl, int(i*4)))
			}
		}
	default:
		return nil
	}
	if pos > limit || pos > 4<<30 {
		return nil
	}
	ext := "psd"
	if ver == 2 {
		ext = "psb"
	}
	return &carveHit{ext: ext, cat: CatFoto, size: pos, confident: true}
}

// carveTS: flussi MPEG-TS (.ts) e AVCHD (.mts/.m2ts) delle videocamere.
func carveTS(d *Disk, off, limit, pkt, syncOff int64) *carveHit {
	w := newWindow(d, off)
	first := w.get(syncOff, 4)
	pid := int(first[1]&0x1F)<<8 | int(first[2])
	// il file inizia con una tabella di sistema (PAT, SDT, NIT, TDT)
	if (pid != 0 && pid != 0x10 && pid != 0x11 && pid != 0x14) || first[1]&0x40 == 0 {
		return nil
	}
	pos := int64(0)
	for pos+pkt <= limit {
		if w.get(pos+syncOff, 1)[0] != 0x47 {
			break
		}
		pos += pkt
	}
	if pos < 64*pkt {
		return nil
	}
	ext := "ts"
	if pkt == 192 {
		ext = "mts"
	}
	return &carveHit{ext: ext, cat: CatVideo, size: pos, confident: true}
}

// insta360Trailer: i file Insta360 (INSV/INSP) hanno in coda un blocco con i
// dati dei sensori, terminato da una firma nota.
func insta360Trailer(d *Disk, end int64, maxTrailer int64) int64 {
	first := d.bytes(end, 512)
	if bytes.Equal(first, make([]byte, 512)) || quickSig(first) {
		return -1
	}
	w := newWindow(d, end)
	for p := int64(0); p < maxTrailer && end+p < d.Size; p += 256 << 10 {
		c := w.get(p, 256<<10+32)
		if i := bytes.Index(c, insta360); i >= 0 {
			return end + p + int64(i) + int64(len(insta360))
		}
		if p > 0 && strongSig(c[:16]) && (end+p)%512 == 0 {
			break
		}
	}
	return -1
}
