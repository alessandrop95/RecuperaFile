package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// exportDiagnostics salva sul Desktop un file con le informazioni utili per
// capire un problema (registro, dispositivi, stato della scansione).
func exportDiagnostics() (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "RecuperaFile %s — diagnostica del %s\r\n", appVersion, time.Now().Format("02/01/2006 15:04:05"))
	fmt.Fprintf(&b, "Sistema: %s/%s, %s\r\n\r\n", runtime.GOOS, runtime.GOARCH, osVersion())
	b.WriteString("=== Dispositivi ===\r\n")
	dj, _ := json.MarshalIndent(listDevices(), "", "  ")
	b.Write(dj)
	b.WriteString("\r\n\r\n=== Scansione ===\r\n")
	sj, _ := json.MarshalIndent(job.snapshot(), "", "  ")
	b.Write(sj)
	b.WriteString("\r\n\r\n=== Recupero ===\r\n")
	rj, _ := json.MarshalIndent(rjob.snapshot(), "", "  ")
	b.Write(rj)
	b.WriteString("\r\n\r\n=== Registro ===\r\n")
	if lb, err := os.ReadFile(logPath()); err == nil {
		if len(lb) > 2<<20 {
			lb = lb[len(lb)-2<<20:]
		}
		b.Write(lb)
	}
	dir := filepath.Dir(defaultDest())
	p := filepath.Join(dir, "RecuperaFile diagnostica "+time.Now().Format("2006-01-02 15-04")+".txt")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return p, nil
}
