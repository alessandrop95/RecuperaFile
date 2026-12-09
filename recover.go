package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type RecoverJob struct {
	mu         sync.Mutex
	State      string   `json:"state"` // idle | running | done | cancelled | error
	Total      int      `json:"total"`
	Done       int      `json:"done"`
	OK         int      `json:"ok"`
	BytesTotal int64    `json:"bytesTotal"`
	BytesDone  int64    `json:"bytesDone"`
	Current    string   `json:"current"`
	Errors     []string `json:"errors"`
	Dest       string   `json:"dest"`
	Message    string   `json:"message"`
	cancel     int32
}

var rjob = &RecoverJob{State: "idle"}

func (r *RecoverJob) snapshot() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string]any{"state": r.State, "total": r.Total, "done": r.Done, "ok": r.OK,
		"bytesTotal": r.BytesTotal, "bytesDone": atomic.LoadInt64(&r.BytesDone), "current": r.Current,
		"errors": r.Errors, "dest": r.Dest, "message": r.Message}
}

var catFolder = map[string]string{CatFoto: "Foto", CatVideo: "Video", CatDocumenti: "Documenti", CatAltro: "Altro"}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(b.String(), " .")
	out = strings.TrimLeft(out, " ")
	if out == "" {
		out = "_"
	}
	base := strings.ToUpper(strings.SplitN(out, ".", 2)[0])
	switch base {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		out = "_" + out
	}
	if r := []rune(out); len(r) > 150 {
		ext := filepath.Ext(out)
		if len(ext) > 12 {
			ext = ""
		}
		out = string(r[:150-len([]rune(ext))]) + ext
	}
	return out
}

func uniquePath(p string) string {
	if _, err := os.Lstat(p); os.IsNotExist(err) {
		return p
	}
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	for i := 2; i < 100000; i++ {
		c := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Lstat(c); os.IsNotExist(err) {
			return c
		}
	}
	return p
}

func targetPath(root string, it *Item, keep bool, dev *DeviceInfo, multiPart bool) string {
	name := sanitizeName(it.Name)
	if it.Source == "Profonda" {
		return filepath.Join(root, "Scansione profonda", catFolder[it.Cat], name)
	}
	if !keep {
		return filepath.Join(root, catFolder[it.Cat], name)
	}
	vol := "Disco"
	if dev != nil {
		if dev.Letter != "" {
			vol = "Unità " + strings.TrimSuffix(dev.Letter, ":")
		} else {
			vol = sanitizeName(dev.Title)
		}
	}
	parts := []string{root, vol}
	if multiPart {
		parts = append(parts, fmt.Sprintf("Partizione %d", it.Part))
	}
	for _, seg := range strings.Split(it.Dir, "\\") {
		if seg = strings.Trim(seg, "[]"); seg != "" {
			parts = append(parts, sanitizeName(seg))
		}
	}
	parts = append(parts, name)
	return filepath.Join(parts...)
}

func startRecover(ids []int, dest string, keep bool) error {
	rjob.mu.Lock()
	if rjob.State == "running" {
		rjob.mu.Unlock()
		return errors.New("un recupero è già in corso")
	}
	rjob.mu.Unlock()
	job.mu.Lock()
	d := job.disk
	dev := job.Device
	multi := len(job.Parts) > 1
	scanning := job.State == "scanning"
	job.mu.Unlock()
	if d == nil {
		return errors.New("il dispositivo analizzato non è disponibile: ricollegalo e riapri la scansione")
	}
	_ = scanning
	dest = strings.TrimSpace(dest)
	if dest == "" || !filepath.IsAbs(dest) {
		return errors.New("scegli una cartella di destinazione valida (percorso completo, es. D:\\File recuperati)")
	}
	if err := checkDestination(dest, dev); err != nil {
		return err
	}
	var items []*Item
	var total int64
	for _, id := range ids {
		if it := job.item(id); it != nil {
			items = append(items, it)
			total += it.Size
		}
	}
	if len(items) == 0 {
		return errors.New("nessun file selezionato")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("impossibile creare la cartella di destinazione: %v", err)
	}
	if free := freeSpace(dest); free > 0 && free < total+16*mb {
		return fmt.Errorf("spazio insufficiente nella destinazione: servono %s, disponibili %s", humanSize(total), humanSize(free))
	}
	rjob.mu.Lock()
	rjob.State, rjob.Total, rjob.Done, rjob.OK, rjob.BytesTotal = "running", len(items), 0, 0, total
	rjob.Current, rjob.Errors, rjob.Dest, rjob.Message = "", []string{}, dest, ""
	atomic.StoreInt64(&rjob.BytesDone, 0)
	atomic.StoreInt32(&rjob.cancel, 0)
	rjob.mu.Unlock()
	go func() {
		buf := make([]byte, 1<<20)
		var report []reportRow
		defer func() { writeReport(dest, dev, report) }()
		for _, it := range items {
			if atomic.LoadInt32(&rjob.cancel) != 0 {
				rjob.mu.Lock()
				rjob.State = "cancelled"
				rjob.mu.Unlock()
				return
			}
			rjob.mu.Lock()
			rjob.Current = it.Name
			rjob.mu.Unlock()
			final, err := writeItem(d, it, targetPath(dest, it, keep, dev, multi), buf)
			report = append(report, reportRow{it: it, path: final, err: err})
			rjob.mu.Lock()
			rjob.Done++
			if err != nil {
				rjob.Errors = append(rjob.Errors, fmt.Sprintf("%s: %v", it.Name, err))
				log.Printf("recupero %s: %v", it.Name, err)
			} else {
				rjob.OK++
			}
			rjob.mu.Unlock()
		}
		rjob.mu.Lock()
		rjob.State = "done"
		rjob.Current = ""
		rjob.mu.Unlock()
	}()
	return nil
}

func writeItem(d *Disk, it *Item, path string, buf []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	path = uniquePath(path)
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	r := newItemReader(d, it)
	var off int64
	for off < it.Size {
		n := int64(len(buf))
		if n > it.Size-off {
			n = it.Size - off
		}
		r.ReadAt(buf[:n], off)
		if _, err := f.Write(buf[:n]); err != nil {
			f.Close()
			return path, err
		}
		off += n
		atomic.AddInt64(&rjob.BytesDone, n)
		if atomic.LoadInt32(&rjob.cancel) != 0 {
			f.Close()
			os.Remove(path)
			return "", errors.New("annullato")
		}
	}
	if err := f.Close(); err != nil {
		return path, err
	}
	if it.Modified != 0 {
		t := time.UnixMilli(it.Modified)
		os.Chtimes(path, t, t)
	}
	return path, nil
}

// itemSection restituisce un lettore con Seek per l'anteprima nel browser.
func itemSection(it *Item) *io.SectionReader {
	job.mu.Lock()
	d := job.disk
	job.mu.Unlock()
	return io.NewSectionReader(newItemReader(d, it), 0, it.Size)
}

type reportRow struct {
	it   *Item
	path string
	err  error
}

var statusLabel = map[string]string{StOttimo: "Ottimo", StVerificare: "Da verificare", StParziale: "Parziale", StSovrascritto: "Sovrascritto", StIntegro: "Non cancellato"}

// writeReport salva nella cartella di destinazione un rapporto HTML e CSV.
func writeReport(dest string, dev *DeviceInfo, rows []reportRow) {
	if len(rows) == 0 {
		return
	}
	stamp := time.Now().Format("2006-01-02 15-04")
	csv := &strings.Builder{}
	csv.WriteString("\ufeffEsito;Nome;Percorso originale;Salvato come;Dimensione (byte);Data;Stato;Note\r\n")
	esc := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	html := &strings.Builder{}
	devName := ""
	if dev != nil {
		devName = dev.Title
	}
	ok := 0
	for _, r := range rows {
		if r.err == nil {
			ok++
		}
	}
	fmt.Fprintf(html, `<!DOCTYPE html><html lang="it"><head><meta charset="utf-8"><title>Rapporto di recupero</title>
<style>body{font:14px "Segoe UI",sans-serif;margin:32px;color:#1c1e22}table{border-collapse:collapse;width:100%%}th,td{text-align:left;padding:6px 8px;border-bottom:1px solid #e3e1db;font-size:13px}th{background:#f4f3ef}.e{color:#b8322a}.s{font-weight:600}</style></head><body>
<h1>Rapporto di recupero</h1><p>Dispositivo: <b>%s</b><br>Data: %s<br>File recuperati: <b>%d</b> di %d</p><table><tr><th>Esito</th><th>Nome</th><th>Percorso originale</th><th>Salvato come</th><th>Dimensione</th><th>Stato</th><th>Note</th></tr>`,
		htmlEsc(devName), time.Now().Format("02/01/2006 15:04"), ok, len(rows))
	for _, r := range rows {
		esito := "Recuperato"
		if r.err != nil {
			esito = "Errore: " + r.err.Error()
		}
		rel, _ := filepath.Rel(dest, r.path)
		date := ""
		if r.it.Modified != 0 {
			date = time.UnixMilli(r.it.Modified).Format("02/01/2006 15:04")
		}
		orig := r.it.Dir
		if r.it.Source == "Profonda" {
			orig = "(scansione profonda)"
		}
		fmt.Fprintf(csv, "%s;%s;%s;%s;%d;%s;%s;%s\r\n", esc(esito), esc(r.it.Name), esc(orig), esc(rel), r.it.Size, esc(date), esc(statusLabel[r.it.Status]), esc(r.it.Note))
		cls := ""
		if r.err != nil {
			cls = ` class="e"`
		}
		fmt.Fprintf(html, "<tr%s><td>%s</td><td class=s>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>\n", cls,
			htmlEsc(esito), htmlEsc(r.it.Name), htmlEsc(orig), htmlEsc(rel), humanSize(r.it.Size), htmlEsc(statusLabel[r.it.Status]), htmlEsc(r.it.Note))
	}
	html.WriteString("</table></body></html>")
	os.WriteFile(filepath.Join(dest, "Rapporto recupero "+stamp+".html"), []byte(html.String()), 0o644)
	os.WriteFile(filepath.Join(dest, "Rapporto recupero "+stamp+".csv"), []byte(csv.String()), 0o644)
}

func htmlEsc(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}
