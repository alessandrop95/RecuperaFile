package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui/index.html ui/icons
var uiFS embed.FS

// icone pubbliche (servite senza token: il browser le chiede da solo)
var publicIcons = map[string]string{
	"/favicon.ico":          "image/x-icon",
	"/icon.svg":             "image/svg+xml",
	"/icon-192.png":         "image/png",
	"/icon-256.png":         "image/png",
	"/icon-512.png":         "image/png",
	"/manifest.webmanifest": "application/manifest+json",
}

const webManifest = `{"name":"RecuperaFile","short_name":"RecuperaFile","display":"standalone","background_color":"#f4f3ef","theme_color":"#0e6b63",
"icons":[{"src":"/icon-192.png","sizes":"192x192","type":"image/png"},{"src":"/icon-512.png","sizes":"512x512","type":"image/png"},{"src":"/icon.svg","sizes":"any","type":"image/svg+xml"}]}`

func serveIcon(w http.ResponseWriter, r *http.Request) bool {
	ct, ok := publicIcons[r.URL.Path]
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "max-age=86400")
	if r.URL.Path == "/manifest.webmanifest" {
		w.Write([]byte(webManifest))
		return true
	}
	b, err := uiFS.ReadFile("ui/icons" + r.URL.Path)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	w.Write(b)
	return true
}

const appVersion = "2.0.1"

// testImages: solo per sviluppo (file immagine al posto dei dischi).
var testImages []string

var (
	token    string
	lastPing int64
	byeAt    int64
	devMu    sync.Mutex
	devCache = map[string]DeviceInfo{}
)

func main() {
	port := flag.Int("port", 0, "porta locale (0 = automatica)")
	noOpen := flag.Bool("noopen", false, "non aprire il browser")
	flag.Parse()
	testImages = flag.Args()

	if lf, err := os.OpenFile(logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		log.SetOutput(io.MultiWriter(lf, os.Stderr))
	}
	if !ensureAdmin() {
		return
	}
	go syncInstalledVersion()
	tb := make([]byte, 16)
	rand.Read(tb)
	token = hex.EncodeToString(tb)

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		messageBox("RecuperaFile", "Impossibile avviare il programma: "+err.Error())
		return
	}
	p := ln.Addr().(*net.TCPAddr).Port
	url := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", p, token)
	log.Printf("RecuperaFile %s in ascolto su %s", appVersion, url)

	mux := http.NewServeMux()
	routes(mux)
	srv := &http.Server{Handler: guard(mux, p)}
	atomic.StoreInt64(&lastPing, time.Now().Unix())
	go watchdog()
	if !*noOpen {
		openBrowser(url)
	}
	srv.Serve(ln)
}

// guard protegge il server locale: accetta solo richieste dalla finestra del
// programma (token segreto) e solo verso 127.0.0.1.
func guard(h http.Handler, port int) http.Handler {
	okHosts := map[string]bool{fmt.Sprintf("127.0.0.1:%d", port): true, fmt.Sprintf("localhost:%d", port): true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !okHosts[r.Host] {
			http.Error(w, "host non consentito", http.StatusForbidden)
			return
		}
		if serveIcon(w, r) {
			return
		}
		t := r.Header.Get("X-Token")
		if t == "" {
			t = r.URL.Query().Get("t")
		}
		if subtle.ConstantTimeCompare([]byte(t), []byte(token)) != 1 {
			http.Error(w, "accesso non autorizzato", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		h.ServeHTTP(w, r)
	})
}

func watchdog() {
	for {
		time.Sleep(5 * time.Second)
		job.mu.Lock()
		busy := job.State == "scanning"
		job.mu.Unlock()
		rjob.mu.Lock()
		busy = busy || rjob.State == "running"
		rjob.mu.Unlock()
		lp := atomic.LoadInt64(&lastPing)
		bye := atomic.LoadInt64(&byeAt)
		now := time.Now().Unix()
		if busy {
			continue
		}
		if (bye > 0 && lp <= bye && now-bye > 20) || now-lp > 30*60 {
			log.Printf("finestra chiusa: uscita")
			os.Exit(0)
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

var mimeByExt = map[string]string{
	"jpg": "image/jpeg", "jpeg": "image/jpeg", "jpe": "image/jpeg", "jfif": "image/jpeg", "png": "image/png", "gif": "image/gif",
	"bmp": "image/bmp", "webp": "image/webp", "avif": "image/avif", "svg": "image/svg+xml", "ico": "image/x-icon",
	"mp4": "video/mp4", "m4v": "video/mp4", "mov": "video/mp4", "webm": "video/webm", "insv": "video/mp4", "lrv": "video/mp4",
	"pdf": "application/pdf", "txt": "text/plain; charset=utf-8", "csv": "text/plain; charset=utf-8", "md": "text/plain; charset=utf-8",
	"mp3": "audio/mpeg", "wav": "audio/wav", "m4a": "audio/mp4", "ogg": "audio/ogg",
}

func routes(mux *http.ServeMux) {
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		b, _ := uiFS.ReadFile("ui/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; style-src 'self' 'unsafe-inline'; script-src 'unsafe-inline'; frame-src 'self'")
		w.Write(bytes.ReplaceAll(b, []byte("{{VERSION}}"), []byte(appVersion)))
	})
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		atomic.StoreInt64(&lastPing, time.Now().Unix())
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/bye", func(w http.ResponseWriter, r *http.Request) {
		atomic.StoreInt64(&byeAt, time.Now().Unix())
		w.WriteHeader(204)
	})
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"ok": true})
		go func() {
			time.Sleep(300 * time.Millisecond)
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/api/devices", func(w http.ResponseWriter, r *http.Request) {
		devs := listDevices()
		devMu.Lock()
		devCache = map[string]DeviceInfo{}
		for _, d := range devs {
			devCache[d.ID] = d
		}
		devMu.Unlock()
		if devs == nil {
			devs = []DeviceInfo{}
		}
		writeJSON(w, map[string]any{"devices": devs, "defaultDest": defaultDest()})
	})
	mux.HandleFunc("/api/scan", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID       string `json:"id"`
			Mode     string `json:"mode"`
			Existing bool   `json:"existing"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			writeErr(w, "richiesta non valida")
			return
		}
		devMu.Lock()
		dev, ok := devCache[req.ID]
		devMu.Unlock()
		if !ok {
			writeErr(w, "dispositivo non trovato: aggiorna l'elenco")
			return
		}
		if req.Mode != "rapida" && req.Mode != "profonda" && req.Mode != "completa" {
			req.Mode = "completa"
		}
		if dev.Kind == "shadow" {
			req.Mode, req.Existing = "rapida", true
		}
		if err := startScan(dev, ScanOpts{Mode: req.Mode, Existing: req.Existing}); err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/cancel", func(w http.ResponseWriter, r *http.Request) {
		atomic.StoreInt32(&job.cancel, 1)
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		atomic.StoreInt64(&lastPing, time.Now().Unix())
		rev, _ := strconv.ParseInt(r.URL.Query().Get("rev"), 10, 64)
		writeJSON(w, map[string]any{"scan": job.snapshot(), "items": job.itemsSince(rev), "recover": rjob.snapshot(),
			"image": ijob.snapshot(), "repair": vjob.snapshot()})
	})
	mux.HandleFunc("/api/pause", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Pause bool `json:"pause"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		v := int32(0)
		if req.Pause {
			v = 1
		}
		atomic.StoreInt32(&job.pause, v)
		if req.Pause {
			go saveSession(job)
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/sessions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"sessions": listSessions()})
	})
	mux.HandleFunc("/api/session/open", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			File   string `json:"file"`
			Resume bool   `json:"resume"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if err := openSavedSession(req.File, req.Resume); err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/session/resume", func(w http.ResponseWriter, r *http.Request) {
		job.mu.Lock()
		f := job.session
		job.mu.Unlock()
		saveSession(job)
		if err := openSavedSession(f, true); err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/session/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			File string `json:"file"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if err := deleteSession(req.File); err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/openimage", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path string `json:"path"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		dev, err := imageDevice(strings.TrimSpace(strings.Trim(req.Path, `"`)))
		if err != nil {
			writeErr(w, "impossibile aprire il file immagine: "+err.Error())
			return
		}
		devMu.Lock()
		devCache[dev.ID] = dev
		devMu.Unlock()
		writeJSON(w, map[string]any{"device": dev})
	})
	mux.HandleFunc("/api/pickfile", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Kind string `json:"kind"`
			Save bool   `json:"save"`
			Name string `json:"name"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		p, err := pickFile(req.Kind, req.Save, req.Name)
		if err != nil {
			writeErr(w, "impossibile aprire la finestra di scelta: scrivi il percorso a mano")
			return
		}
		writeJSON(w, map[string]string{"path": p})
	})
	mux.HandleFunc("/api/verify", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("id"))
		it := job.item(id)
		job.mu.Lock()
		d := job.disk
		job.mu.Unlock()
		if it == nil || d == nil {
			http.NotFound(w, r)
			return
		}
		if !it.checked && it.Status != StIntegro {
			verifyItem(d, it)
			job.touch(it)
		}
		writeJSON(w, it)
	})
	mux.HandleFunc("/api/diag", func(w http.ResponseWriter, r *http.Request) {
		p, err := exportDiagnostics()
		if err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]string{"path": p})
	})
	registerExtra(mux)
	mux.HandleFunc("/api/file", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("id"))
		it := job.item(id)
		if it == nil {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("preview") == "1" && rawPhotoExt[it.Ext] {
			if b := rawPreview(itemSection(it), it.Size, false); b != nil {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Write(b)
				return
			}
			http.NotFound(w, r)
			return
		}
		ct := mimeByExt[it.Ext]
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		http.ServeContent(w, r, "", time.Time{}, itemSection(it))
	})
	mux.HandleFunc("/api/thumb", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("id"))
		it := job.item(id)
		if it == nil {
			http.NotFound(w, r)
			return
		}
		sec := itemSection(it)
		if rawPhotoExt[it.Ext] {
			if b := rawPreview(sec, it.Size, true); b != nil {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Write(b)
				return
			}
			http.NotFound(w, r)
			return
		}
		if it.Ext == "jpg" || it.Ext == "jpeg" || it.Ext == "jpe" || it.Ext == "jfif" {
			if th := jpegThumb(sec); th != nil {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Write(th)
				return
			}
		}
		ct := mimeByExt[it.Ext]
		if !strings.HasPrefix(ct, "image/") || it.Size > 25*mb {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ct)
		io.Copy(w, sec)
	})
	mux.HandleFunc("/api/pickfolder", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Start string `json:"start"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		p, err := pickFolder(req.Start)
		if err != nil {
			writeErr(w, "impossibile aprire la finestra di scelta: scrivi il percorso a mano")
			return
		}
		writeJSON(w, map[string]string{"path": p})
	})
	mux.HandleFunc("/api/recover", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs  []int  `json:"ids"`
			Dest string `json:"dest"`
			Keep bool   `json:"keep"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			writeErr(w, "richiesta non valida")
			return
		}
		if err := startRecover(req.IDs, req.Dest, req.Keep); err != nil {
			msg := err.Error()
			writeErr(w, strings.ToUpper(msg[:1])+msg[1:])
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/recover/cancel", func(w http.ResponseWriter, r *http.Request) {
		atomic.StoreInt32(&rjob.cancel, 1)
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/openfolder", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path string `json:"path"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Path != "" {
			openFolder(req.Path)
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}

// jpegThumb estrae la miniatura EXIF da un JPEG (veloce, senza decodifica).
func jpegThumb(r io.ReaderAt) []byte {
	head := make([]byte, 128<<10)
	n, _ := r.ReadAt(head, 0)
	head = head[:n]
	pos := 2
	for pos+4 < len(head) {
		if head[pos] != 0xFF {
			return nil
		}
		m := head[pos+1]
		ln := int(be16(head, pos+2))
		if m == 0xDA || m == 0xD9 {
			return nil
		}
		if m == 0xE1 && pos+4+ln <= len(head) {
			seg := head[pos+4 : pos+2+ln]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				t := seg[6:]
				_, o, l := parseExif(t)
				if o > 0 && l > 0 && o+l <= len(t) && t[o] == 0xFF && t[o+1] == 0xD8 {
					return t[o : o+l]
				}
			}
		}
		pos += 2 + ln
	}
	return nil
}

var rawPhotoExt = map[string]bool{"cr2": true, "cr3": true, "nef": true, "nrw": true, "arw": true, "srf": true, "sr2": true,
	"dng": true, "orf": true, "rw2": true, "pef": true, "srw": true, "raf": true, "x3f": true, "3fr": true, "erf": true,
	"kdc": true, "mrw": true, "tif": true, "tiff": true, "psd": true, "insp": true}

// rawPreview estrae l'anteprima JPEG incorporata in un file RAW (o TIFF/PSD).
// small=true preferisce l'immagine più piccola adatta a una miniatura.
func rawPreview(r io.ReaderAt, size int64, small bool) []byte {
	n := size
	if n > 24<<20 {
		n = 24 << 20
	}
	buf := make([]byte, n)
	r.ReadAt(buf, 0)
	td := NewDisk(readerDev{r}, size, 512)
	var best []byte
	for i := 0; i+4 < len(buf); {
		k := bytes.Index(buf[i:], []byte{0xFF, 0xD8, 0xFF})
		if k < 0 {
			break
		}
		off := int64(i + k)
		if hit := carveJPEG(td, off, size-off); hit != nil && hit.size > 8<<10 && hit.size < 30<<20 {
			if best == nil || (small && hit.size < int64(len(best)) && hit.size > 20<<10) || (!small && hit.size > int64(len(best))) {
				best = make([]byte, hit.size)
				r.ReadAt(best, off)
			}
			i = int(off + hit.size)
			continue
		}
		i += k + 3
	}
	return best
}
