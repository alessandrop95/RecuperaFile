package main

import (
	"io"
	"path/filepath"
	"strings"
	"time"
)

// Categorie mostrate nell'interfaccia.
const (
	CatFoto      = "foto"
	CatVideo     = "video"
	CatDocumenti = "documenti"
	CatAltro     = "altro"
)

// Stato di recuperabilità di un file.
const (
	StOttimo       = "ottimo"       // dati probabilmente intatti
	StParziale     = "parziale"     // una parte dei dati è stata riutilizzata
	StSovrascritto = "sovrascritto" // dati quasi certamente sovrascritti
	StVerificare   = "verificare"   // scansione profonda: integrità non verificabile
	StIntegro      = "integro"      // file non cancellato (ancora presente)
)

var extCategory = map[string]string{}

func init() {
	add := func(cat string, exts string) {
		for _, e := range strings.Fields(exts) {
			extCategory[e] = cat
		}
	}
	add(CatFoto, "jpg jpeg jpe jfif png gif bmp tif tiff heic heif webp avif cr2 cr3 crw nef nrw arw srf sr2 dng orf rw2 raf srw pef raw x3f 3fr erf kdc mrw psd psb svg ico insp")
	add(CatVideo, "mp4 m4v mov avi mkv wmv asf flv webm 3gp 3g2 mts m2ts ts mpg mpeg mpe vob mxf insv lrv dv divx ogv f4v")
	add(CatDocumenti, "pdf doc docx docm dot dotx dotm xls xlsx xlsm xlsb xlt xltx ppt pptx pptm pps ppsx pot potx odt ods odp odg rtf txt csv md epub pages numbers key one msg eml vsd vsdx pub xps oxps tex")
	add(CatAltro, "mp3 wav m4a flac aac ogg oga wma opus aif aiff zip rar 7z")
}

func categoryOf(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	return extCategory[ext]
}

// Run è un tratto contiguo di dati sul dispositivo. Off < 0 indica un tratto
// "sparse" (da riempire con zeri).
type Run struct {
	Off int64
	Len int64
}

// Item è un file trovato durante la scansione.
type Item struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Dir       string `json:"dir"`
	Ext       string `json:"ext"`
	Cat       string `json:"cat"`
	Size      int64  `json:"size"`
	Modified  int64  `json:"mtime"` // millisecondi unix, 0 se sconosciuto
	Source    string `json:"src"`   // NTFS, FAT32, exFAT, Profonda
	Named     bool   `json:"named"` // nome originale noto
	Deleted   bool   `json:"del"`
	Status    string `json:"status"`
	Note      string `json:"note,omitempty"`
	Part      int    `json:"part"`
	Camera    string `json:"cam,omitempty"`
	Dup       int    `json:"dup,omitempty"`    // gruppo di file identici
	Hidden    bool   `json:"hidden,omitempty"` // doppione di un file con nome
	Fragments int    `json:"frag,omitempty"`
	Rev       int64  `json:"rev"`

	runs     []Run
	resident []byte
	altRuns  [][]Run // posizioni alternative da verificare (FAT/exFAT)
	checked  bool
}

func (it *Item) setTime(t time.Time) {
	if t.IsZero() || t.Year() < 1985 || t.Year() > 2100 {
		return
	}
	it.Modified = t.UnixMilli()
}

func (it *Item) firstOffset() int64 {
	for _, r := range it.runs {
		if r.Len > 0 {
			return r.Off
		}
	}
	return -1
}

// itemReader espone i dati di un file come io.ReaderAt.
type itemReader struct {
	d   *Disk
	it  *Item
	pos []int64 // offset logico di inizio di ogni run
}

func newItemReader(d *Disk, it *Item) *itemReader {
	ir := &itemReader{d: d, it: it}
	var p int64
	for _, r := range it.runs {
		ir.pos = append(ir.pos, p)
		p += r.Len
	}
	return ir
}

func (ir *itemReader) ReadAt(b []byte, off int64) (int, error) {
	size := ir.it.Size
	if off >= size {
		return 0, io.EOF
	}
	want := len(b)
	if int64(want) > size-off {
		want = int(size - off)
	}
	if ir.it.resident != nil {
		n := copy(b[:want], ir.it.resident[off:])
		for i := n; i < want; i++ {
			b[i] = 0
		}
		if want < len(b) {
			return want, io.EOF
		}
		return want, nil
	}
	done := 0
	for done < want {
		cur := off + int64(done)
		// trova il run
		idx := -1
		lo, hi := 0, len(ir.pos)-1
		for lo <= hi {
			m := (lo + hi) / 2
			if ir.pos[m] <= cur {
				idx = m
				lo = m + 1
			} else {
				hi = m - 1
			}
		}
		if idx < 0 || cur >= ir.pos[idx]+ir.it.runs[idx].Len {
			// oltre i run noti: zeri
			for i := done; i < want; i++ {
				b[i] = 0
			}
			done = want
			break
		}
		r := ir.it.runs[idx]
		inRun := cur - ir.pos[idx]
		n := int64(want - done)
		if n > r.Len-inRun {
			n = r.Len - inRun
		}
		if r.Off < 0 {
			for i := int64(0); i < n; i++ {
				b[done+int(i)] = 0
			}
		} else {
			ir.d.ReadAt(b[done:done+int(n)], r.Off+inRun)
		}
		done += int(n)
	}
	if want < len(b) {
		return want, io.EOF
	}
	return want, nil
}
