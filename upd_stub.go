package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Controllo degli aggiornamenti tramite le release GitHub del progetto.
// Per pubblicare una nuova versione: crea una release con tag "vX.Y.Z" e
// allega RecuperaFile.exe e RecuperaFile.exe.sha256 (hash SHA-256 in esadecimale).
const updateRepo = "alessandrop95/RecuperaFile"

type releaseInfo struct {
	Tag    string `json:"tag_name"`
	URL    string `json:"html_url"`
	Body   string `json:"body"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

func parseVer(s string) []int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	var out []int
	for _, p := range strings.Split(s, ".") {
		n, _ := strconv.Atoi(strings.TrimFunc(p, func(r rune) bool { return r < '0' || r > '9' }))
		out = append(out, n)
	}
	return out
}

func newerVersion(a, b string) bool {
	x, y := parseVer(a), parseVer(b)
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q int
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if p != q {
			return p > q
		}
	}
	return false
}

var httpc = &http.Client{Timeout: 20 * time.Second}

func latestRelease() (*releaseInfo, error) {
	req, _ := http.NewRequest("GET", "https://api.github.com/repos/"+updateRepo+"/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "RecuperaFile/"+appVersion)
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, errors.New("nessuna connessione a Internet")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil, errors.New("nessuna versione pubblicata")
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("risposta del server %d", resp.StatusCode)
	}
	var r releaseInfo
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

func assetURL(r *releaseInfo, name string) string {
	for _, a := range r.Assets {
		if strings.EqualFold(a.Name, name) {
			return a.URL
		}
	}
	return ""
}

func download(url string, w io.Writer, limit int64) error {
	c := &http.Client{Timeout: 10 * time.Minute}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "RecuperaFile/"+appVersion)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download non riuscito (%d)", resp.StatusCode)
	}
	_, err = io.Copy(w, io.LimitReader(resp.Body, limit))
	return err
}

func registerUpdate(mux *http.ServeMux) {
	mux.HandleFunc("/api/update/check", func(w http.ResponseWriter, r *http.Request) {
		rel, err := latestRelease()
		if err != nil {
			writeJSON(w, map[string]any{"available": false, "error": err.Error()})
			return
		}
		avail := newerVersion(rel.Tag, appVersion)
		can := canSelfUpdate() && assetURL(rel, "RecuperaFile.exe") != "" && assetURL(rel, "RecuperaFile.exe.sha256") != ""
		writeJSON(w, map[string]any{"available": avail, "version": strings.TrimPrefix(rel.Tag, "v"), "url": rel.URL, "canInstall": can, "notes": rel.Body})
	})
	mux.HandleFunc("/api/update/install", func(w http.ResponseWriter, r *http.Request) {
		rel, err := latestRelease()
		if err != nil {
			writeErr(w, err.Error())
			return
		}
		if !newerVersion(rel.Tag, appVersion) {
			writeErr(w, "nessun aggiornamento disponibile")
			return
		}
		exeURL, sumURL := assetURL(rel, "RecuperaFile.exe"), assetURL(rel, "RecuperaFile.exe.sha256")
		if exeURL == "" || sumURL == "" || !canSelfUpdate() {
			writeErr(w, "aggiornamento automatico non disponibile: scaricalo dalla pagina ufficiale")
			return
		}
		var sumBuf strings.Builder
		if err := download(sumURL, &sumBuf, 4096); err != nil {
			writeErr(w, err.Error())
			return
		}
		want := strings.ToLower(strings.Fields(sumBuf.String() + " x")[0])
		tmp := filepath.Join(os.TempDir(), "RecuperaFile-aggiornamento.exe")
		f, err := os.Create(tmp)
		if err != nil {
			writeErr(w, err.Error())
			return
		}
		h := sha256.New()
		err = download(exeURL, io.MultiWriter(f, h), 200<<20)
		f.Close()
		if err != nil {
			os.Remove(tmp)
			writeErr(w, err.Error())
			return
		}
		if hex.EncodeToString(h.Sum(nil)) != want {
			os.Remove(tmp)
			writeErr(w, "il file scaricato non corrisponde a quello pubblicato: aggiornamento annullato")
			return
		}
		atomic32Cancel()
		saveSession(job)
		if err := installUpdate(tmp); err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		go func() {
			time.Sleep(500 * time.Millisecond)
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/api/openurl", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if strings.HasPrefix(req.URL, "https://github.com/"+updateRepo) {
			openURL(req.URL)
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}

func atomic32Cancel() {
	cancelAll()
}
