package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// Esegue una scansione completa su un'immagine e recupera tutto in OUT.
// Uso: IMG=... MODE=completa OUT=... go test -run TestHarness -v
func TestHarness(t *testing.T) {
	img := os.Getenv("IMG")
	if img == "" {
		t.Skip("IMG non impostato")
	}
	testImages = []string{img}
	devs := listDevices()
	dev := devs[0]
	mode := os.Getenv("MODE")
	if mode == "" {
		mode = "completa"
	}
	if err := startScan(dev, ScanOpts{Mode: mode, Existing: os.Getenv("EXISTING") == "1"}); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(50 * time.Millisecond)
		s := job.snapshot()
		if s["state"] != "scanning" {
			fmt.Println("stato:", s["state"], s["message"], "parti:", s["parts"])
			break
		}
	}
	items := job.itemsSince(0)
	var vis []*Item
	for _, it := range items {
		if !it.Hidden {
			vis = append(vis, it)
		}
	}
	items = vis
	sort.Slice(items, func(i, j int) bool {
		return items[i].Source+items[i].Dir+items[i].Name < items[j].Source+items[j].Dir+items[j].Name
	})
	var ids []int
	for _, it := range items {
		fmt.Printf("%-9s %-12s %-10s %-30s %-24s %9d %s %s %s\n", it.Source, it.Status, it.Cat, it.Name, it.Dir, it.Size,
			time.UnixMilli(it.Modified).Format("2006-01-02 15:04"), it.Camera, it.Note)
		ids = append(ids, it.ID)
	}
	out := os.Getenv("OUT")
	if out == "" {
		return
	}
	os.RemoveAll(out)
	if err := startRecover(ids, out, true); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(50 * time.Millisecond)
		s := rjob.snapshot()
		if s["state"] != "running" {
			fmt.Println("recupero:", s["state"], "ok:", s["ok"], "errori:", s["errors"])
			break
		}
	}
	filepath.Walk(out, func(p string, info os.FileInfo, err error) error { return nil })
}
