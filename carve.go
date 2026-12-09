package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"strings"
	"time"
	"unicode/utf16"
)

// carveHit descrive un file individuato dalla scansione profonda.
type carveHit struct {
	ext       string
	cat       string
	size      int64
	confident bool // struttura del file verificata fino alla fine
	verified  bool // integrità verificata (es. CRC PNG)
	truncated bool
	mtime     time.Time
	camera    string
}

const (
	mb = int64(1) << 20
)

// window: lettura sequenziale a blocchi a partire da un offset assoluto.
type window struct {
	d     *Disk
	start int64
	buf   []byte
	bpos  int64 // offset relativo dell'inizio di buf
}

func newWindow(d *Disk, start int64) *window { return &window{d: d, start: start, bpos: -1} }

func (w *window) load(rel int64) {
	const chunk = 256 << 10
	w.bpos = rel / chunk * chunk
	w.buf = w.d.bytes(w.start+w.bpos, chunk)
}

func (w *window) get(rel int64, n int) []byte {
	if rel < 0 {
		return make([]byte, n)
	}
	if w.bpos < 0 || rel < w.bpos || rel+int64(n) > w.bpos+int64(len(w.buf)) {
		if n > 128<<10 {
			return w.d.bytes(w.start+rel, n)
		}
		w.load(rel)
		if rel+int64(n) > w.bpos+int64(len(w.buf)) {
			return w.d.bytes(w.start+rel, n)
		}
	}
	o := rel - w.bpos
	return w.buf[o : o+int64(n)]
}

// chunkFrom restituisce i dati disponibili dal punto rel fino alla fine del blocco caricato.
func (w *window) chunkFrom(rel int64) []byte {
	if w.bpos < 0 || rel < w.bpos || rel >= w.bpos+int64(len(w.buf)) {
		w.load(rel)
	}
	return w.buf[rel-w.bpos:]
}

// strongSig riconosce l'inizio di un altro file noto (usato per fermarsi
// quando un file è troncato o frammentato).
func strongSig(b []byte) bool {
	if len(b) < 16 {
		return false
	}
	switch {
	case b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF && (b[3] == 0xE0 || b[3] == 0xE1 || b[3] == 0xDB || b[3] == 0xEE || b[3] == 0xE2):
		return true
	case bytes.HasPrefix(b, pngMagic):
		return true
	case bytes.HasPrefix(b, []byte("%PDF-")):
		return true
	case bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a")):
		return true
	case string(b[4:8]) == "ftyp" && be32(b, 0) >= 12 && be32(b, 0) <= 512:
		return true
	case bytes.HasPrefix(b, []byte("RIFF")) && (string(b[8:12]) == "AVI " || string(b[8:12]) == "WEBP"):
		return true
	case bytes.HasPrefix(b, oleMagic), bytes.HasPrefix(b, asfMagic), bytes.HasPrefix(b, ebmlMagic):
		return true
	}
	return false
}

var (
	pngMagic     = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	oleMagic     = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	asfMagic     = []byte{0x30, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	ebmlMagic    = []byte{0x1A, 0x45, 0xDF, 0xA3}
	asfFileProps = []byte{0xA1, 0xDC, 0xAB, 0x8C, 0x47, 0xA9, 0xCF, 0x11, 0x8E, 0xE4, 0x00, 0xC0, 0x0C, 0x20, 0x53, 0x65}
)

// carveAt prova a riconoscere un file che inizia a off (head = primi byte).
func carveAt(d *Disk, off int64, head []byte) *carveHit {
	if len(head) < 64 {
		return nil
	}
	limit := d.Size - off
	switch {
	case head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF:
		return carveJPEG(d, off, limit)
	case bytes.HasPrefix(head, pngMagic):
		return carvePNG(d, off, limit)
	case bytes.HasPrefix(head, []byte("GIF87a")) || bytes.HasPrefix(head, []byte("GIF89a")):
		return carveGIF(d, off, limit)
	case string(head[4:8]) == "ftyp" || ((string(head[4:8]) == "wide" || string(head[4:8]) == "moov" || string(head[4:8]) == "mdat") && be32(head, 0) >= 8):
		return carveISO(d, off, limit)
	case bytes.HasPrefix(head, []byte("RIFF")):
		return carveRIFF(d, off, limit, head)
	case bytes.HasPrefix(head, []byte("%PDF-")):
		return carvePDF(d, off, limit)
	case bytes.HasPrefix(head, []byte("PK\x03\x04")):
		return carveZIP(d, off, limit, head)
	case bytes.HasPrefix(head, oleMagic):
		return carveOLE(d, off, limit, head)
	case bytes.HasPrefix(head, asfMagic):
		return carveASF(d, off, limit, head)
	case bytes.HasPrefix(head, ebmlMagic):
		return carveMKV(d, off, limit, head)
	case bytes.HasPrefix(head, []byte("II*\x00")) || bytes.HasPrefix(head, []byte("MM\x00*")) || bytes.HasPrefix(head, []byte("IIRO")) || bytes.HasPrefix(head, []byte("IIU\x00")):
		return carveTIFF(d, off, limit, head)
	case head[0] == 'B' && head[1] == 'M':
		if h := carveBMP(head, limit); h != nil {
			return h
		}
	}
	return carveAt2(d, off, head)
}

// ---------- JPEG ----------

func carveJPEG(d *Disk, off, limit int64) *carveHit {
	const maxJPEG = 80 * mb
	if limit > maxJPEG {
		limit = maxJPEG
	}
	w := newWindow(d, off)
	pos := int64(2)
	seenSOF, seenSOS := false, false
	var mtime time.Time
	camera := ""
	first := true
	// dopo l'inizio dei dati compressi, una struttura non valida indica un
	// file interrotto o frammentato: lo si segnala come incompleto
	broken := func() *carveHit {
		if seenSOS && pos > 4096 {
			return &carveHit{ext: "jpg", cat: CatFoto, size: pos, truncated: true, mtime: mtime, camera: camera}
		}
		return nil
	}
	for pos+4 < limit {
		h := w.get(pos, 4)
		if h[0] != 0xFF {
			return broken()
		}
		m := h[1]
		if m == 0xFF { // byte di riempimento
			pos++
			continue
		}
		if first {
			first = false
			if !(m >= 0xE0 && m <= 0xEF) && m != 0xDB && m != 0xC4 && m != 0xFE && !(m >= 0xC0 && m <= 0xC2) {
				return nil
			}
		}
		pos += 2
		switch {
		case m == 0xD9:
			if !seenSOF || !seenSOS || pos < 512 {
				return nil
			}
			h := &carveHit{ext: "jpg", cat: CatFoto, size: pos, confident: true, mtime: mtime, camera: camera}
			if strings.Contains(strings.ToLower(camera), "insta360") {
				if e := insta360Trailer(d, off+pos, 8<<20); e > 0 {
					h.size, h.ext = e-off, "insp"
				}
			}
			return h
		case m >= 0xD0 && m <= 0xD7, m == 0x01:
			continue
		}
		ln := int64(be16(h, 2))
		if ln < 2 {
			return broken()
		}
		if m == 0xE1 && mtime.IsZero() && ln > 14 {
			seg := w.get(pos+2, int(min64(ln-2, 64<<10)))
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				ei := parseExifInfo(seg[6:])
				mtime, camera = ei.taken, cameraName(ei.make, ei.model)
			}
		}
		if m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC {
			seenSOF = true
		}
		pos += ln
		if m == 0xDA {
			seenSOS = true
			// dati compressi: cerca il prossimo marcatore
			end, trunc := scanEntropy(w, off, pos, limit)
			if trunc {
				if end-0 < 4096 {
					return nil
				}
				return &carveHit{ext: "jpg", cat: CatFoto, size: end, truncated: true, mtime: mtime, camera: camera}
			}
			pos = end
		}
	}
	return nil
}

// scanEntropy cerca la fine dei dati compressi JPEG. Restituisce la posizione
// del marcatore successivo, oppure (pos, true) se il file sembra troncato.
func scanEntropy(w *window, abs, pos, limit int64) (int64, bool) {
outer:
	for pos < limit {
		c := w.chunkFrom(pos)
		if len(c) == 0 {
			return pos, true
		}
		if int64(len(c)) > limit-pos {
			c = c[:limit-pos]
		}
		n := len(c)
		i := 0
		for i < n {
			a := abs + pos + int64(i)
			if a%512 == 0 && pos+int64(i) > 0 && i+16 <= n && strongSig(c[i:i+16]) {
				return pos + int64(i), true
			}
			end := i + int(512-a%512)
			if end > n {
				end = n
			}
			for i < end {
				jj := bytes.IndexByte(c[i:end], 0xFF)
				if jj < 0 {
					break
				}
				idx := i + jj
				var nx byte
				if idx+1 < n {
					nx = c[idx+1]
				} else {
					nx = w.get(pos+int64(idx)+1, 1)[0]
					if nx == 0x00 || (nx >= 0xD0 && nx <= 0xD7) || nx == 0xFF {
						pos += int64(idx) + 1
						continue outer
					}
					return pos + int64(idx), false
				}
				if nx == 0x00 || (nx >= 0xD0 && nx <= 0xD7) || nx == 0xFF {
					i = idx + 1
					continue
				}
				return pos + int64(idx), false
			}
			i = end
		}
		pos += int64(n)
	}
	return limit, true
}

type exifInfo struct {
	taken              time.Time
	make, model        string
	thumbOff, thumbLen int
}

// parseExif legge data di scatto, fotocamera e miniatura da un blocco TIFF/EXIF.
func parseExif(t []byte) (time.Time, int, int) {
	e := parseExifInfo(t)
	return e.taken, e.thumbOff, e.thumbLen
}

func parseExifInfo(t []byte) exifInfo {
	var ei exifInfo
	if len(t) < 8 {
		return ei
	}
	var bo binary.ByteOrder
	switch string(t[0:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return ei
	}
	readIFD := func(o int, fn func(tag, typ uint16, cnt uint32, val int)) int {
		if o <= 0 || o+2 > len(t) {
			return 0
		}
		n := int(bo.Uint16(t[o:]))
		if n > 1000 || o+2+n*12+4 > len(t) {
			return 0
		}
		for i := 0; i < n; i++ {
			e := o + 2 + i*12
			fn(bo.Uint16(t[e:]), bo.Uint16(t[e+2:]), bo.Uint32(t[e+4:]), e+8)
		}
		return int(bo.Uint32(t[o+2+n*12:]))
	}
	str := func(typ uint16, cnt uint32, val int) string {
		if typ != 2 || cnt == 0 || cnt > 256 {
			return ""
		}
		o := val
		if cnt > 4 {
			o = int(bo.Uint32(t[val:]))
		}
		if o+int(cnt) > len(t) {
			return ""
		}
		return strings.TrimSpace(strings.TrimRight(string(t[o:o+int(cnt)]), "\x00 "))
	}
	parseDT := func(s string) time.Time {
		if len(s) < 19 {
			return time.Time{}
		}
		x, err := time.ParseInLocation("2006:01:02 15:04:05", s[:19], time.Local)
		if err != nil {
			return time.Time{}
		}
		return x
	}
	exifIFD := 0
	var dt0 time.Time
	next := readIFD(int(bo.Uint32(t[4:])), func(tag, typ uint16, cnt uint32, val int) {
		switch tag {
		case 0x8769:
			exifIFD = int(bo.Uint32(t[val:]))
		case 0x0132:
			dt0 = parseDT(str(typ, cnt, val))
		case 0x010F:
			ei.make = str(typ, cnt, val)
		case 0x0110:
			ei.model = str(typ, cnt, val)
		}
	})
	if exifIFD > 0 {
		readIFD(exifIFD, func(tag, typ uint16, cnt uint32, val int) {
			if tag == 0x9003 && ei.taken.IsZero() {
				ei.taken = parseDT(str(typ, cnt, val))
			}
		})
	}
	if ei.taken.IsZero() {
		ei.taken = dt0
	}
	if next > 0 {
		readIFD(next, func(tag, typ uint16, cnt uint32, val int) {
			switch tag {
			case 0x0201:
				ei.thumbOff = int(bo.Uint32(t[val:]))
			case 0x0202:
				ei.thumbLen = int(bo.Uint32(t[val:]))
			}
		})
	}
	return ei
}

// cameraName compone marca e modello senza ripetizioni ("Canon Canon EOS 80D").
func cameraName(mk, model string) string {
	mk = strings.TrimSpace(mk)
	model = strings.TrimSpace(model)
	if model == "" {
		return mk
	}
	if mk != "" && !strings.HasPrefix(strings.ToUpper(model), strings.ToUpper(strings.Fields(mk)[0])) {
		return mk + " " + model
	}
	return model
}

// jpegExif estrae le informazioni EXIF dall'inizio di un JPEG.
func jpegExif(r io.ReaderAt) exifInfo {
	head := make([]byte, 128<<10)
	n, _ := r.ReadAt(head, 0)
	head = head[:n]
	pos := 2
	for pos+4 < len(head) {
		if head[pos] != 0xFF {
			break
		}
		m := head[pos+1]
		ln := int(be16(head, pos+2))
		if m == 0xDA || m == 0xD9 || ln < 2 {
			break
		}
		if m == 0xE1 && pos+2+ln <= len(head) {
			seg := head[pos+4 : pos+2+ln]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return parseExifInfo(seg[6:])
			}
		}
		pos += 2 + ln
	}
	return exifInfo{}
}

// ---------- PNG ----------

func carvePNG(d *Disk, off, limit int64) *carveHit {
	const maxPNG = 200 * mb
	if limit > maxPNG {
		limit = maxPNG
	}
	w := newWindow(d, off)
	pos := int64(8)
	allOK := true
	first := true
	for pos+12 <= limit {
		h := w.get(pos, 8)
		ln := int64(be32(h, 0))
		typ := h[4:8]
		for _, c := range typ {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return nil
			}
		}
		if first && string(typ) != "IHDR" {
			return nil
		}
		first = false
		if ln > 0x7FFFFFFF || pos+12+ln > limit {
			return nil
		}
		// verifica CRC
		crc := crc32.NewIEEE()
		crc.Write(typ)
		rem := ln
		p := pos + 8
		for rem > 0 {
			n := rem
			if n > 64<<10 {
				n = 64 << 10
			}
			crc.Write(w.get(p, int(n)))
			p += n
			rem -= n
		}
		if crc.Sum32() != be32(w.get(pos+8+ln, 4), 0) {
			allOK = false
		}
		pos += 12 + ln
		if string(typ) == "IEND" {
			return &carveHit{ext: "png", cat: CatFoto, size: pos, confident: true, verified: allOK}
		}
	}
	return nil
}

// ---------- GIF ----------

func carveGIF(d *Disk, off, limit int64) *carveHit {
	if limit > 60*mb {
		limit = 60 * mb
	}
	w := newWindow(d, off)
	h := w.get(0, 13)
	pos := int64(13)
	if h[10]&0x80 != 0 {
		pos += 3 << (uint(h[10]&7) + 1)
	}
	skipBlocks := func() bool {
		for pos < limit {
			n := int64(w.get(pos, 1)[0])
			pos++
			if n == 0 {
				return true
			}
			pos += n
		}
		return false
	}
	images := 0
	for pos < limit {
		b := w.get(pos, 1)[0]
		pos++
		switch b {
		case 0x3B:
			if images == 0 {
				return nil
			}
			return &carveHit{ext: "gif", cat: CatFoto, size: pos, confident: true}
		case 0x21:
			pos++ // etichetta
			if !skipBlocks() {
				return nil
			}
		case 0x2C:
			id := w.get(pos, 9)
			pos += 9
			if id[8]&0x80 != 0 {
				pos += 3 << (uint(id[8]&7) + 1)
			}
			pos++ // dimensione minima codice LZW
			if !skipBlocks() {
				return nil
			}
			images++
		default:
			return nil
		}
	}
	return nil
}

// ---------- ISO BMFF: MP4, MOV, HEIC, CR3, 3GP ----------

func validBoxType(t []byte) bool {
	for _, c := range t {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ' ' || c == 0xA9) {
			return false
		}
	}
	return true
}

func carveISO(d *Disk, off, limit int64) *carveHit {
	w := newWindow(d, off)
	pos := int64(0)
	ext := "mov"
	cat := CatVideo
	seen := map[string]bool{}
	var mtime time.Time
	truncated := false
	for pos+8 <= limit {
		h := w.get(pos, 16)
		size := int64(be32(h, 0))
		typ := string(h[4:8])
		if !validBoxType(h[4:8]) {
			break
		}
		hdr := int64(8)
		if size == 1 {
			size = int64(be64(h, 8))
			hdr = 16
		} else if size == 0 {
			// si estende fino alla fine: non determinabile
			break
		}
		if size < hdr {
			break
		}
		if pos == 0 && typ == "ftyp" {
			if size < 12 || size > 1024 {
				return nil
			}
			fb := w.get(0, int(size))
			ext, cat = brandExt(fb)
		}
		if typ == "moov" {
			mv := w.get(pos+hdr, 512)
			if i := bytes.Index(mv, []byte("mvhd")); i >= 4 && i+16 < len(mv) {
				var secs uint64
				if mv[i+4] == 1 && i+20 <= len(mv) {
					secs = be64(mv, i+8)
				} else {
					secs = uint64(be32(mv, i+8))
				}
				if secs > 0 {
					mtime = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(secs) * time.Second)
				}
			}
		}
		seen[typ] = true
		if pos+size > limit {
			truncated = true
			pos = limit
			break
		}
		pos += size
	}
	ok := (seen["moov"] || seen["moof"]) && seen["mdat"]
	if ext == "heic" || ext == "avif" {
		ok = seen["meta"]
	}
	if !ok {
		if seen["ftyp"] && seen["mdat"] && pos > 64<<10 {
			// video incompleto (indice mancante): lo segnaliamo come parziale
			return &carveHit{ext: ext, cat: cat, size: pos, truncated: true, mtime: mtime}
		}
		return nil
	}
	h := &carveHit{ext: ext, cat: cat, size: pos, confident: !truncated, truncated: truncated, mtime: mtime}
	if !truncated && ext == "mp4" {
		if e := insta360Trailer(d, off+pos, 16<<20); e > 0 {
			h.size, h.ext = e-off, "insv"
		}
	}
	return h
}

func brandExt(ftyp []byte) (string, string) {
	brands := []string{string(ftyp[8:12])}
	for i := 16; i+4 <= len(ftyp); i += 4 {
		brands = append(brands, string(ftyp[i:i+4]))
	}
	has := func(b string) bool {
		for _, x := range brands {
			if x == b {
				return true
			}
		}
		return false
	}
	major := brands[0]
	switch {
	case major == "qt  ":
		return "mov", CatVideo
	case major == "crx ":
		return "cr3", CatFoto
	case major == "avif" || major == "avis" || (major == "mif1" && has("avif")):
		return "avif", CatFoto
	case major == "heic" || major == "heix" || major == "heim" || major == "heis" || major == "mif1" || major == "msf1" || major == "hevc":
		return "heic", CatFoto
	case strings.HasPrefix(major, "3g2"):
		return "3g2", CatVideo
	case strings.HasPrefix(major, "3gp") || strings.HasPrefix(major, "3ge"):
		return "3gp", CatVideo
	case strings.HasPrefix(major, "M4V"):
		return "m4v", CatVideo
	case major == "M4A " || major == "M4B ":
		return "m4a", CatAltro
	}
	return "mp4", CatVideo
}

// ---------- RIFF: AVI, WEBP, WAV ----------

func carveRIFF(d *Disk, off, limit int64, head []byte) *carveHit {
	form := string(head[8:12])
	size := int64(le32(head, 4)) + 8
	if size < 64 || size > limit {
		return nil
	}
	switch form {
	case "AVI ":
		// AVI OpenDML: ulteriori blocchi RIFF AVIX
		total := size
		for i := 0; i < 1000 && total+12 <= limit; i++ {
			h := d.bytes(off+total, 12)
			if string(h[0:4]) != "RIFF" || string(h[8:12]) != "AVIX" {
				break
			}
			total += int64(le32(h, 4)) + 8
		}
		if total > limit {
			return nil
		}
		return &carveHit{ext: "avi", cat: CatVideo, size: total, confident: true}
	case "WEBP":
		return &carveHit{ext: "webp", cat: CatFoto, size: size, confident: true}
	case "WAVE":
		return &carveHit{ext: "wav", cat: CatAltro, size: size, confident: true}
	}
	return nil
}

// ---------- PDF ----------

func carvePDF(d *Disk, off, limit int64) *carveHit {
	const maxPDF = 400 * mb
	if limit > maxPDF {
		limit = maxPDF
	}
	w := newWindow(d, off)
	lastEnd := int64(-1)
	eof := []byte("%%EOF")
	for sec := int64(0); sec < limit; sec += 512 {
		c := w.get(sec, 512+8)
		if sec > 0 && strongSig(c[:16]) {
			break
		}
		for i := 0; i < 512; {
			j := bytes.Index(c[i:], eof)
			if j < 0 {
				break
			}
			e := sec + int64(i+j) + 5
			t := w.get(e, 2)
			if t[0] == '\r' && t[1] == '\n' {
				e += 2
			} else if t[0] == '\n' || t[0] == '\r' {
				e++
			}
			if e <= limit {
				lastEnd = e
			}
			i += j + 5
		}
		if lastEnd >= 0 && sec-lastEnd > 2*mb {
			break
		}
	}
	if lastEnd < 0 {
		return nil
	}
	return &carveHit{ext: "pdf", cat: CatDocumenti, size: lastEnd, confident: true}
}

// ---------- ZIP / Office Open XML / OpenDocument ----------

func carveZIP(d *Disk, off, limit int64, head []byte) *carveHit {
	nl := int(le16(head, 26))
	xl := int(le16(head, 28))
	if nl == 0 || nl > 512 || le16(head, 4) > 100 {
		return nil
	}
	const maxZIP = 600 * mb
	if limit > maxZIP {
		limit = maxZIP
	}
	w := newWindow(d, off)
	firstName := string(w.get(30, nl))
	for _, c := range firstName {
		if c < 0x20 {
			return nil
		}
	}
	eocd := []byte("PK\x05\x06")
	for sec := int64(0); sec < limit; sec += 512 {
		c := w.get(sec, 512+22)
		if sec > 0 && strongSig(c[:16]) {
			return nil
		}
		for i := 0; i < 512; {
			j := bytes.Index(c[i:], eocd)
			if j < 0 {
				break
			}
			p := sec + int64(i+j)
			e := w.get(p, 22)
			cdSize := int64(le32(e, 12))
			cdOff := int64(le32(e, 16))
			cl := int64(le16(e, 20))
			if (cdOff+cdSize == p) || cdOff == 0xFFFFFFFF {
				size := p + 22 + cl
				ext, cat := zipKind(w, firstName, nl, xl, cdOff, cdSize)
				return &carveHit{ext: ext, cat: cat, size: size, confident: true}
			}
			i += j + 4
		}
	}
	return nil
}

func zipKind(w *window, firstName string, nl, xl int, cdOff, cdSize int64) (string, string) {
	if firstName == "mimetype" {
		mt := string(w.get(int64(30+nl+xl), 60))
		switch {
		case strings.HasPrefix(mt, "application/vnd.oasis.opendocument.text"):
			return "odt", CatDocumenti
		case strings.HasPrefix(mt, "application/vnd.oasis.opendocument.spreadsheet"):
			return "ods", CatDocumenti
		case strings.HasPrefix(mt, "application/vnd.oasis.opendocument.presentation"):
			return "odp", CatDocumenti
		case strings.HasPrefix(mt, "application/epub+zip"):
			return "epub", CatDocumenti
		}
	}
	names := firstName
	if cdOff != 0xFFFFFFFF && cdSize > 0 && cdSize < 8*mb {
		names = string(w.get(cdOff, int(cdSize)))
	}
	switch {
	case strings.Contains(names, "word/"):
		return "docx", CatDocumenti
	case strings.Contains(names, "xl/"):
		return "xlsx", CatDocumenti
	case strings.Contains(names, "ppt/"):
		return "pptx", CatDocumenti
	case strings.Contains(names, "visio/"):
		return "vsdx", CatDocumenti
	}
	return "zip", CatAltro
}

// ---------- OLE2: DOC, XLS, PPT (Office 97-2003) ----------

func carveOLE(d *Disk, off, limit int64, head []byte) *carveHit {
	shift := le16(head, 30)
	if shift != 9 && shift != 12 {
		return nil
	}
	ss := int64(1) << shift
	nFAT := int64(le32(head, 44))
	dirSec := int64(le32(head, 48))
	difatSec := le32(head, 68)
	nDifat := int64(le32(head, 72))
	if nFAT == 0 || nFAT > 50000 {
		return nil
	}
	hdr := d.bytes(off, 512)
	var fatSecs []uint32
	for i := 0; i < 109 && int64(len(fatSecs)) < nFAT; i++ {
		fatSecs = append(fatSecs, le32(hdr, 76+4*i))
	}
	for k := int64(0); k < nDifat && int64(len(fatSecs)) < nFAT && difatSec < 0xFFFFFFFA; k++ {
		b := d.bytes(off+(int64(difatSec)+1)*ss, int(ss))
		per := int(ss/4) - 1
		for i := 0; i < per && int64(len(fatSecs)) < nFAT; i++ {
			fatSecs = append(fatSecs, le32(b, 4*i))
		}
		difatSec = le32(b, int(ss)-4)
	}
	maxIdx := int64(-1)
	per := ss / 4
	fat := make([]uint32, 0, int64(len(fatSecs))*per)
	for fi, fs := range fatSecs {
		if fs >= 0xFFFFFFFA {
			fat = append(fat, make([]uint32, per)...)
			continue
		}
		b := d.bytes(off+(int64(fs)+1)*ss, int(ss))
		for i := int64(0); i < per; i++ {
			fat = append(fat, le32(b, int(i*4)))
			if le32(b, int(i*4)) != 0xFFFFFFFF {
				idx := int64(fi)*per + i
				if idx > maxIdx {
					maxIdx = idx
				}
			}
		}
	}
	if maxIdx < 0 {
		return nil
	}
	size := (maxIdx + 2) * ss
	if size > limit || size > 500*mb {
		return nil
	}
	// tipo di documento dal nome dei flussi (segue la catena della directory)
	var dir []byte
	for k, sec := 0, dirSec; k < 64 && sec >= 0 && sec < int64(len(fat)); k++ {
		dir = append(dir, d.bytes(off+(sec+1)*ss, int(ss))...)
		nx := fat[sec]
		if nx >= 0xFFFFFFFA {
			break
		}
		sec = int64(nx)
	}
	ext := ""
	for e := 0; e+128 <= len(dir); e += 128 {
		nlen := int(le16(dir, e+64))
		if nlen < 2 || nlen > 64 {
			continue
		}
		u := make([]uint16, nlen/2-1)
		for k := range u {
			u[k] = le16(dir, e+2*k)
		}
		n := string(utf16.Decode(u))
		switch {
		case n == "WordDocument" || n == "1Table" || n == "0Table":
			ext = "doc"
		case n == "Workbook" || n == "Book":
			ext = "xls"
		case n == "PowerPoint Document":
			ext = "ppt"
		case n == "VisioDocument":
			ext = "vsd"
		case strings.HasPrefix(n, "__substg1.0_"):
			ext = "msg"
		}
		if ext != "" {
			break
		}
	}
	if ext == "" {
		return nil // es. Thumbs.db o installer: non sono documenti
	}
	return &carveHit{ext: ext, cat: CatDocumenti, size: size, confident: true}
}

// ---------- ASF: WMV ----------

func carveASF(d *Disk, off, limit int64, head []byte) *carveHit {
	hsize := int64(le64(head, 16))
	if hsize < 30 || hsize > 16*mb {
		return nil
	}
	h := d.bytes(off, int(hsize))
	p := 30
	for p+24 <= len(h) {
		osz := int(le64(h, p+16))
		if osz < 24 || p+osz > len(h) {
			break
		}
		if bytes.Equal(h[p:p+16], asfFileProps) && osz >= 48 {
			fsz := int64(le64(h, p+40))
			if fsz > hsize && fsz <= limit {
				return &carveHit{ext: "wmv", cat: CatVideo, size: fsz, confident: true}
			}
			return nil
		}
		p += osz
	}
	return nil
}

// ---------- Matroska: MKV, WEBM ----------

func readVint(b []byte) (val int64, n int, unknown bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	n = 1
	mask := byte(0x80)
	for b[0]&mask == 0 {
		mask >>= 1
		n++
	}
	if n > len(b) {
		return 0, 0, false
	}
	val = int64(b[0] & (mask - 1))
	allOnes := val == int64(mask-1)
	for i := 1; i < n; i++ {
		val = val<<8 | int64(b[i])
		if b[i] != 0xFF {
			allOnes = false
		}
	}
	return val, n, allOnes
}

func carveMKV(d *Disk, off, limit int64, head []byte) *carveHit {
	sz, n, _ := readVint(head[4:])
	if n == 0 || sz > 256 {
		return nil
	}
	hdrEnd := int64(4+n) + sz
	ext := "mkv"
	if bytes.Contains(d.bytes(off, int(hdrEnd)), []byte("webm")) {
		ext = "webm"
	}
	s := d.bytes(off+hdrEnd, 16)
	if !bytes.HasPrefix(s, []byte{0x18, 0x53, 0x80, 0x67}) {
		return nil
	}
	segSize, m, unknown := readVint(s[4:])
	if m == 0 || unknown {
		return nil
	}
	total := hdrEnd + 4 + int64(m) + segSize
	if total > limit {
		return &carveHit{ext: ext, cat: CatVideo, size: limit, truncated: true}
	}
	return &carveHit{ext: ext, cat: CatVideo, size: total, confident: true}
}

// ---------- TIFF e RAW fotocamere ----------

func carveTIFF(d *Disk, off, limit int64, head []byte) *carveHit {
	var bo binary.ByteOrder = binary.LittleEndian
	if head[0] == 'M' {
		bo = binary.BigEndian
	}
	first := int64(bo.Uint32(head[4:]))
	if first < 8 || first > 4*mb {
		return nil
	}
	if limit > 250*mb {
		limit = 250 * mb
	}
	maxEnd := int64(0)
	make_ := ""
	isDNG := false
	visited := map[int64]bool{}
	typeSize := map[uint16]int64{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4}
	var queue []int64
	queue = append(queue, first)
	ifds := 0
	readVals := func(typ uint16, cnt uint32, valOff int64, inline []byte) []int64 {
		if cnt > 200000 {
			return nil
		}
		ts := typeSize[typ]
		var raw []byte
		if ts*int64(cnt) <= 4 {
			raw = inline
		} else {
			raw = d.bytes(off+valOff, int(ts*int64(cnt)))
		}
		out := make([]int64, 0, cnt)
		for i := 0; i < int(cnt); i++ {
			switch typ {
			case 3:
				out = append(out, int64(bo.Uint16(raw[i*2:])))
			case 4, 13:
				out = append(out, int64(bo.Uint32(raw[i*4:])))
			default:
				return out
			}
		}
		return out
	}
	for len(queue) > 0 && ifds < 64 {
		o := queue[0]
		queue = queue[1:]
		if o <= 0 || o >= limit || visited[o] {
			continue
		}
		visited[o] = true
		ifds++
		b := d.bytes(off+o, 2)
		n := int(bo.Uint16(b))
		if n == 0 || n > 1000 {
			if ifds == 1 {
				return nil
			}
			continue
		}
		ent := d.bytes(off+o+2, n*12+4)
		var stripOff, stripLen, tileOff, tileLen []int64
		var jOff, jLen int64
		for i := 0; i < n; i++ {
			e := ent[i*12:]
			tag := bo.Uint16(e)
			typ := bo.Uint16(e[2:])
			cnt := bo.Uint32(e[4:])
			ts, ok := typeSize[typ]
			if !ok {
				if ifds == 1 {
					return nil
				}
				continue
			}
			dataLen := ts * int64(cnt)
			if dataLen > 4 {
				vo := int64(bo.Uint32(e[8:]))
				if vo+dataLen <= limit && vo+dataLen > maxEnd {
					maxEnd = vo + dataLen
				}
			}
			switch tag {
			case 0x010F:
				vals := e[8:12]
				if dataLen > 4 {
					vals = d.bytes(off+int64(bo.Uint32(e[8:])), int(min64(dataLen, 64)))
				}
				make_ = strings.ToUpper(strings.TrimRight(string(vals), "\x00 "))
			case 0xC612:
				isDNG = true
			case 0x0111:
				stripOff = readVals(typ, cnt, int64(bo.Uint32(e[8:])), e[8:12])
			case 0x0117:
				stripLen = readVals(typ, cnt, int64(bo.Uint32(e[8:])), e[8:12])
			case 0x0144:
				tileOff = readVals(typ, cnt, int64(bo.Uint32(e[8:])), e[8:12])
			case 0x0145:
				tileLen = readVals(typ, cnt, int64(bo.Uint32(e[8:])), e[8:12])
			case 0x0201:
				jOff = int64(bo.Uint32(e[8:]))
			case 0x0202:
				jLen = int64(bo.Uint32(e[8:]))
			case 0x014A, 0x8769:
				for _, x := range readVals(4, cnt, int64(bo.Uint32(e[8:])), e[8:12]) {
					queue = append(queue, x)
				}
			}
		}
		upd := func(offs, lens []int64) {
			for i := 0; i < len(offs) && i < len(lens); i++ {
				if e := offs[i] + lens[i]; e <= limit && e > maxEnd {
					maxEnd = e
				}
			}
		}
		upd(stripOff, stripLen)
		upd(tileOff, tileLen)
		if jOff > 0 && jOff+jLen <= limit && jOff+jLen > maxEnd {
			maxEnd = jOff + jLen
		}
		nx := int64(bo.Uint32(ent[n*12:]))
		if nx > 0 {
			queue = append(queue, nx)
		}
	}
	if maxEnd < 4096 {
		return nil
	}
	ext := "tif"
	switch {
	case bytes.HasPrefix(head, []byte("IIRO")):
		ext = "orf"
	case bytes.HasPrefix(head, []byte("IIU\x00")):
		ext = "rw2"
	case string(head[8:10]) == "CR":
		ext = "cr2"
	case isDNG:
		ext = "dng"
	case strings.HasPrefix(make_, "NIKON"):
		ext = "nef"
	case strings.HasPrefix(make_, "SONY"):
		ext = "arw"
	case strings.HasPrefix(make_, "PENTAX") || strings.HasPrefix(make_, "RICOH"):
		ext = "pef"
	case strings.HasPrefix(make_, "SAMSUNG"):
		ext = "srw"
	case strings.HasPrefix(make_, "OLYMPUS"):
		ext = "orf"
	}
	return &carveHit{ext: ext, cat: CatFoto, size: maxEnd, confident: true}
}

// ---------- BMP ----------

func carveBMP(head []byte, limit int64) *carveHit {
	size := int64(le32(head, 2))
	dataOff := le32(head, 10)
	dib := le32(head, 14)
	if le32(head, 6) != 0 || size < 1024 || size > 200*mb || size > limit {
		return nil
	}
	if dib != 12 && dib != 40 && dib != 52 && dib != 56 && dib != 108 && dib != 124 {
		return nil
	}
	if dataOff < 14+dib || int64(dataOff) >= size {
		return nil
	}
	if dib >= 40 {
		w := int32(le32(head, 18))
		h := int32(le32(head, 22))
		bpp := le16(head, 28)
		if w <= 0 || w > 30000 || h == 0 || h > 30000 || h < -30000 || (bpp != 1 && bpp != 4 && bpp != 8 && bpp != 16 && bpp != 24 && bpp != 32) {
			return nil
		}
	}
	return &carveHit{ext: "bmp", cat: CatFoto, size: size, confident: true}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
