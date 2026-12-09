//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func listDevices() []DeviceInfo {
	var out []DeviceInfo
	for i, p := range testImages {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		kind := "volume"
		if filepath.Ext(p) == ".disk" {
			kind = "disk"
		}
		out = append(out, DeviceInfo{ID: fmt.Sprintf("img:%d", i), Kind: kind, Title: filepath.Base(p),
			Size: st.Size(), Path: p, Bus: "USB", Removable: true, FS: "immagine", Letter: fmt.Sprintf("%c:", 'E'+i)})
	}
	return out
}

type fileDev struct{ f *os.File }

func (f *fileDev) ReadAt(p []byte, off int64) (int, error) { return f.f.ReadAt(p, off) }
func (f *fileDev) Close() error                            { return f.f.Close() }

func openDevice(dev DeviceInfo) (rawDevice, int64, int, error) {
	f, err := os.Open(dev.Path)
	if err != nil {
		return nil, 0, 0, err
	}
	st, _ := f.Stat()
	return &fileDev{f}, st.Size(), 512, nil
}

func checkDestination(dest string, dev *DeviceInfo) error { return nil }

func pickFolder(start string) (string, error) {
	return "", errors.New("selettore cartelle non disponibile su questo sistema")
}

func openFolder(path string) {}

func openBrowser(url string) { fmt.Println("Apri:", url) }

func messageBox(title, text string) { fmt.Println(title+":", text) }

func ensureAdmin() bool { return true }

func defaultDest() string { return filepath.Join(os.TempDir(), "File recuperati") }

func freeSpace(path string) int64 {
	var st syscall.Statfs_t
	for p := path; ; p = filepath.Dir(p) {
		if syscall.Statfs(p, &st) == nil {
			return int64(st.Bavail) * int64(st.Bsize)
		}
		if p == filepath.Dir(p) {
			return 0
		}
	}
}

func logPath() string { return filepath.Join(os.TempDir(), "RecuperaFile.log") }

func pickFile(kind string, save bool, name string) (string, error) {
	return "", errors.New("non disponibile")
}

func osVersion() string { return "sviluppo" }

func listShadows(map[string]string) []DeviceInfo { return nil }

func canSelfUpdate() bool               { return false }
func installUpdate(newExe string) error { return errors.New("non supportato") }
func openURL(u string)                  {}

func syncInstalledVersion() {}
