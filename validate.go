package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// readerDev adatta un io.ReaderAt a rawDevice, per riusare gli analizzatori
// della scansione profonda come strumenti di verifica.
type readerDev struct{ r io.ReaderAt }

func (x readerDev) ReadAt(p []byte, off int64) (int, error) { return x.r.ReadAt(p, off) }
func (x readerDev) Close() error                            { return nil }

type checkResult struct {
	status string // "" = non verificabile
	note   string
	frac   float64
}

var checkableExt = map[string]bool{
	"jpg": true, "jpeg": true, "jpe": true, "jfif": true, "png": true, "gif": true, "bmp": true, "tif": true, "tiff": true,
	"cr2": true, "nef": true, "arw": true, "dng": true, "orf": true, "rw2": true, "pef": true, "srw": true, "raf": true,
	"mp4": true, "m4v": true, "mov": true, "3gp": true, "heic": true, "heif": true, "cr3": true, "insv": true, "avif": true,
	"avi": true, "mkv": true, "webm": true, "wmv": true, "pdf": true, "docx": true, "xlsx": true, "pptx": true,
	"docm": true, "xlsm": true, "pptm": true, "odt": true, "ods": true, "odp": true, "epub": true, "zip": true, "vsdx": true,
	"doc": true, "xls": true, "ppt": true, "psd": true, "rar": true, "7z": true, "mp3": true, "ogg": true, "flac": true,
	"wav": true, "webp": true, "mts": true, "m2ts": true, "insp": true, "msg": true,
}

func isJPEGExt(e string) bool {
	return e == "jpg" || e == "jpeg" || e == "jpe" || e == "jfif" || e == "insp"
}

// checkData verifica il contenuto di un file (dati letti tramite r).
func checkData(r io.ReaderAt, size int64, ext string) checkResult {
	if !checkableExt[ext] || size <= 0 {
		return checkResult{}
	}
	head := make([]byte, 512)
	r.ReadAt(head, 0)
	if bytes.Equal(head[:64], make([]byte, 64)) {
		return checkResult{status: StSovrascritto, note: "il file contiene solo zeri"}
	}
	if isJPEGExt(ext) {
		res := checkJPEG(r, []Run{{0, size}})
		switch {
		case res.ok:
			return checkResult{status: StOttimo, note: "immagine verificata", frac: 1}
		case res.structure:
			pct := int(res.frac * 100)
			if pct < 1 {
				return checkResult{status: StSovrascritto, note: "dati dell'immagine non validi", frac: res.frac}
			}
			return checkResult{status: StParziale, note: fmt.Sprintf("immagine leggibile circa al %d%%", pct), frac: res.frac}
		default:
			return checkResult{status: StSovrascritto, note: "intestazione dell'immagine non valida"}
		}
	}
	td := NewDisk(readerDev{r}, size, 512)
	hit := carveAt(td, 0, head)
	if hit == nil {
		return checkResult{status: StSovrascritto, note: "il contenuto non corrisponde al tipo di file"}
	}
	if hit.truncated || hit.size > size {
		return checkResult{status: StParziale, note: "file incompleto"}
	}
	switch {
	case hit.ext == "png":
		if hit.verified {
			return checkResult{status: StOttimo, note: "immagine verificata", frac: 1}
		}
		return checkResult{status: StParziale, note: "alcuni blocchi dell'immagine sono danneggiati"}
	case hit.cat == CatDocumenti && (hit.ext == "docx" || hit.ext == "xlsx" || hit.ext == "pptx" || hit.ext == "odt" || hit.ext == "ods" || hit.ext == "odp" || hit.ext == "epub" || hit.ext == "vsdx") || hit.ext == "zip":
		if err := checkZIP(r, size); err != "" {
			return checkResult{status: StParziale, note: err}
		}
		return checkResult{status: StOttimo, note: "contenuto verificato", frac: 1}
	case hit.ext == "pdf":
		if !checkPDF(r, hit.size) {
			return checkResult{status: StParziale, note: "indice del PDF non valido: potrebbe aprirsi solo in parte"}
		}
		return checkResult{status: StOttimo, note: "struttura verificata", frac: 1}
	case hit.cat == CatVideo && (hit.ext == "mp4" || hit.ext == "mov" || hit.ext == "m4v" || hit.ext == "3gp" || hit.ext == "3g2"):
		if msg := checkMP4(r, hit.size); msg != "" {
			return checkResult{status: StParziale, note: msg}
		}
		return checkResult{status: StOttimo, note: "struttura verificata", frac: 1}
	}
	if hit.confident {
		return checkResult{status: StOttimo, note: "struttura verificata", frac: 1}
	}
	return checkResult{}
}

func checkZIP(r io.ReaderAt, size int64) string {
	zr, err := zip.NewReader(io.NewSectionReader(r, 0, size), size)
	if err != nil {
		return "archivio danneggiato"
	}
	var total int64
	bad := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			bad++
			continue
		}
		n, err := io.Copy(io.Discard, io.LimitReader(rc, 1<<30))
		rc.Close()
		total += n
		if err != nil {
			bad++
		}
		if total > 1<<30 {
			break
		}
	}
	if bad > 0 {
		return fmt.Sprintf("%d parti interne danneggiate", bad)
	}
	return ""
}

func checkPDF(r io.ReaderAt, size int64) bool {
	n := int64(4096)
	if n > size {
		n = size
	}
	tail := make([]byte, n)
	r.ReadAt(tail, size-n)
	i := bytes.LastIndex(tail, []byte("startxref"))
	if i < 0 {
		return false
	}
	f := strings.Fields(string(tail[i+9:]))
	if len(f) == 0 {
		return false
	}
	x, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil || x <= 0 || x >= size {
		return false
	}
	b := make([]byte, 64)
	r.ReadAt(b, x)
	return bytes.HasPrefix(b, []byte("xref")) || bytes.Contains(b, []byte(" obj"))
}

// checkMP4 controlla che i blocchi audio/video indicati nell'indice (moov)
// cadano dentro il file.
func checkMP4(r io.ReaderAt, size int64) string {
	var moovOff, moovLen int64 = -1, 0
	var pos int64
	for pos+8 <= size {
		h := make([]byte, 16)
		r.ReadAt(h, pos)
		bs := int64(be32(h, 0))
		hdr := int64(8)
		if bs == 1 {
			bs = int64(be64(h, 8))
			hdr = 16
		}
		if bs < hdr {
			break
		}
		if string(h[4:8]) == "moov" {
			moovOff, moovLen = pos+hdr, bs-hdr
		}
		pos += bs
	}
	if moovOff < 0 || moovLen <= 0 || moovLen > 256<<20 {
		return "indice del video mancante"
	}
	moov := make([]byte, moovLen)
	r.ReadAt(moov, moovOff)
	maxOff := int64(0)
	var walk func(b []byte, depth int)
	walk = func(b []byte, depth int) {
		for p := 0; p+8 <= len(b) && depth < 8; {
			sz := int(be32(b, p))
			typ := string(b[p+4 : p+8])
			if sz < 8 || p+sz > len(b) {
				return
			}
			body := b[p+8 : p+sz]
			switch typ {
			case "trak", "mdia", "minf", "stbl", "edts", "dinf":
				walk(body, depth+1)
			case "stco", "co64":
				if len(body) >= 8 {
					n := int(be32(body, 4))
					w := 4
					if typ == "co64" {
						w = 8
					}
					for i := 0; i < n && 8+(i+1)*w <= len(body); i++ {
						var o int64
						if w == 4 {
							o = int64(be32(body, 8+i*4))
						} else {
							o = int64(be64(body, 8+i*8))
						}
						if o > maxOff {
							maxOff = o
						}
					}
				}
			}
			p += sz
		}
	}
	walk(moov, 0)
	if maxOff >= size {
		return "il video è incompleto: manca la parte finale"
	}
	return ""
}
