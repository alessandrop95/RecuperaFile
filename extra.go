package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

func registerExtra(mux *http.ServeMux) {
	mux.HandleFunc("/api/shadows", func(w http.ResponseWriter, r *http.Request) {
		devs := listShadows(nil)
		devMu.Lock()
		for _, d := range devs {
			devCache[d.ID] = d
		}
		devMu.Unlock()
		if devs == nil {
			devs = []DeviceInfo{}
		}
		writeJSON(w, map[string]any{"shadows": devs})
	})
	mux.HandleFunc("/api/image/start", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID   string `json:"id"`
			Dest string `json:"dest"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		devMu.Lock()
		dev, ok := devCache[req.ID]
		devMu.Unlock()
		if !ok {
			writeErr(w, "dispositivo non trovato: aggiorna l'elenco")
			return
		}
		dest := strings.TrimSpace(strings.Trim(req.Dest, `"`))
		if !strings.HasSuffix(strings.ToLower(dest), ".img") {
			dest += ".img"
		}
		if err := startImaging(dev, dest); err != nil {
			writeErr(w, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/image/control", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Action string `json:"action"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		switch req.Action {
		case "pause":
			atomic.StoreInt32(&ijob.pause, 1)
		case "resume":
			atomic.StoreInt32(&ijob.pause, 0)
		case "cancel":
			atomic.StoreInt32(&ijob.cancel, 1)
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	registerRepair(mux)
	registerUpdate(mux)
}

// cancelAll interrompe scansione e copia in corso (prima di un aggiornamento).
func cancelAll() {
	atomic.StoreInt32(&job.cancel, 1)
	atomic.StoreInt32(&ijob.cancel, 1)
	time.Sleep(300 * time.Millisecond)
}
