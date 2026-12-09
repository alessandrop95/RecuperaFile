//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGetLogicalDrives     = kernel32.NewProc("GetLogicalDrives")
	procGetDriveTypeW        = kernel32.NewProc("GetDriveTypeW")
	procGetVolumeInformation = kernel32.NewProc("GetVolumeInformationW")
	procGetDiskFreeSpaceEx   = kernel32.NewProc("GetDiskFreeSpaceExW")
	shell32                  = syscall.NewLazyDLL("shell32.dll")
	procIsUserAnAdmin        = shell32.NewProc("IsUserAnAdmin")
	procShellExecuteW        = shell32.NewProc("ShellExecuteW")
	user32                   = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW          = user32.NewProc("MessageBoxW")
)

const (
	ioctlDiskGetLengthInfo      = 0x0007405C
	ioctlDiskGetDriveGeometryEx = 0x000700A0
	ioctlStorageQueryProperty   = 0x002D1400
	ioctlVolumeGetDiskExtents   = 0x00560000
	fsctlAllowExtendedDasdIO    = 0x00090083
	createNoWindow              = 0x08000000
)

type winDev struct{ h syscall.Handle }

func (w *winDev) ReadAt(p []byte, off int64) (int, error) {
	var ov syscall.Overlapped
	ov.Offset = uint32(off)
	ov.OffsetHigh = uint32(off >> 32)
	var n uint32
	err := syscall.ReadFile(w.h, p, &n, &ov)
	if err != nil {
		return int(n), err
	}
	if int(n) < len(p) {
		return int(n), io.ErrUnexpectedEOF
	}
	return int(n), nil
}

func (w *winDev) Close() error { return syscall.CloseHandle(w.h) }

func openHandle(path string) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
}

func ioctl(h syscall.Handle, code uint32, in []byte, outSize int) ([]byte, error) {
	out := make([]byte, outSize)
	var ret uint32
	var inPtr, outPtr *byte
	if len(in) > 0 {
		inPtr = &in[0]
	}
	if outSize > 0 {
		outPtr = &out[0]
	}
	err := syscall.DeviceIoControl(h, code, inPtr, uint32(len(in)), outPtr, uint32(outSize), &ret, nil)
	if err != nil {
		return nil, err
	}
	return out[:ret], nil
}

func handleSize(h syscall.Handle) int64 {
	b, err := ioctl(h, ioctlDiskGetLengthInfo, nil, 8)
	if err != nil || len(b) < 8 {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(b))
}

func handleSector(h syscall.Handle) int {
	b, err := ioctl(h, ioctlDiskGetDriveGeometryEx, nil, 256)
	if err != nil || len(b) < 24 {
		return 512
	}
	s := int(binary.LittleEndian.Uint32(b[20:]))
	if s < 512 || s > 65536 || s%512 != 0 {
		return 512
	}
	return s
}

func queryProperty(h syscall.Handle, id uint32) []byte {
	in := make([]byte, 12)
	binary.LittleEndian.PutUint32(in, id)
	b, err := ioctl(h, ioctlStorageQueryProperty, in, 1024)
	if err != nil {
		return nil
	}
	return b
}

func cstr(b []byte, off uint32) string {
	if off == 0 || int(off) >= len(b) {
		return ""
	}
	e := int(off)
	for e < len(b) && b[e] != 0 {
		e++
	}
	return strings.TrimSpace(string(b[off:e]))
}

var busNames = map[uint32]string{1: "SCSI", 3: "ATA", 7: "USB", 0x0A: "SAS", 0x0B: "SATA", 0x0C: "SD", 0x0D: "MMC", 0x11: "NVMe", 0x13: "UFS"}

func fillDiskProps(info *DeviceInfo, h syscall.Handle) {
	if b := queryProperty(h, 0); len(b) >= 36 {
		info.Removable = b[10] != 0
		bus := binary.LittleEndian.Uint32(b[28:])
		info.Bus = busNames[bus]
		vendor := cstr(b, binary.LittleEndian.Uint32(b[12:]))
		product := cstr(b, binary.LittleEndian.Uint32(b[16:]))
		info.Model = strings.TrimSpace(vendor + " " + product)
	}
	if b := queryProperty(h, 7); len(b) >= 9 {
		info.SSD = b[8] == 0
	}
	if b := queryProperty(h, 8); len(b) >= 9 {
		info.Trim = b[8] != 0
	}
	if info.Bus == "NVMe" {
		info.SSD = true
	}
}

func volumeDiskNumbers(letter string) []int {
	h, err := openHandle(`\\.\` + letter)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(h)
	b, err := ioctl(h, ioctlVolumeGetDiskExtents, nil, 8+24*32)
	if err != nil || len(b) < 8 {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(b))
	var out []int
	for i := 0; i < n && 8+24*i+4 <= len(b); i++ {
		out = append(out, int(binary.LittleEndian.Uint32(b[8+24*i:])))
	}
	return out
}

func utf16Ptr(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func volumeInfo(root string) (label, fs string) {
	lb := make([]uint16, 261)
	fb := make([]uint16, 261)
	r, _, _ := procGetVolumeInformation.Call(uintptr(unsafe.Pointer(utf16Ptr(root))),
		uintptr(unsafe.Pointer(&lb[0])), 261, 0, 0, 0, uintptr(unsafe.Pointer(&fb[0])), 261)
	if r == 0 {
		return "", ""
	}
	return syscall.UTF16ToString(lb), syscall.UTF16ToString(fb)
}

func freeSpace(path string) int64 {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return 0
	}
	var free uint64
	r, _, _ := procGetDiskFreeSpaceEx.Call(uintptr(unsafe.Pointer(utf16Ptr(vol+`\`))), uintptr(unsafe.Pointer(&free)), 0, 0)
	if r == 0 {
		return 0
	}
	return int64(free)
}

func listDevices() []DeviceInfo {
	var out []DeviceInfo
	sysDrive := strings.ToUpper(os.Getenv("SystemDrive"))
	if sysDrive == "" {
		sysDrive = "C:"
	}
	sysDisks := volumeDiskNumbers(sysDrive)
	health := diskHealth()
	mask, _, _ := procGetLogicalDrives.Call()
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		letter := string(rune('A'+i)) + ":"
		root := letter + `\`
		t, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(utf16Ptr(root))))
		if t != 2 && t != 3 && t != 6 { // rimovibile, fisso, RAM disk
			continue
		}
		info := DeviceInfo{ID: "vol:" + letter, Kind: "volume", Letter: letter, Path: `\\.\` + letter, System: letter == sysDrive}
		info.Label, info.FS = volumeInfo(root)
		if info.FS == "" {
			info.FS = "RAW (non leggibile da Windows)"
		}
		info.Free = freeSpace(root)
		h, err := openHandle(info.Path)
		if err != nil {
			continue
		}
		info.Size = handleSize(h)
		syscall.CloseHandle(h)
		if info.Size == 0 {
			continue // lettore di schede vuoto
		}
		info.DiskNumbers = volumeDiskNumbers(letter)
		if len(info.DiskNumbers) > 0 {
			if ph, err := openHandle(fmt.Sprintf(`\\.\PhysicalDrive%d`, info.DiskNumbers[0])); err == nil {
				fillDiskProps(&info, ph)
				syscall.CloseHandle(ph)
			}
		}
		if t == 2 {
			info.Removable = true
		}
		if len(info.DiskNumbers) > 0 {
			if hh, ok := health[info.DiskNumbers[0]]; ok {
				info.Health, info.HealthNote = hh[0], hh[1]
			}
		}
		name := info.Label
		if name == "" {
			if info.Removable || info.Bus == "USB" {
				name = "Disco rimovibile"
			} else {
				name = "Disco locale"
			}
		}
		info.Title = fmt.Sprintf("%s (%s)", name, letter)
		out = append(out, info)
	}
	for n := 0; n < 32; n++ {
		path := fmt.Sprintf(`\\.\PhysicalDrive%d`, n)
		h, err := openHandle(path)
		if err != nil {
			continue
		}
		info := DeviceInfo{ID: fmt.Sprintf("disk:%d", n), Kind: "disk", Path: path, DiskNumbers: []int{n}}
		info.Size = handleSize(h)
		fillDiskProps(&info, h)
		syscall.CloseHandle(h)
		if info.Size == 0 {
			continue
		}
		for _, s := range sysDisks {
			if s == n {
				info.System = true
			}
		}
		if hh, ok := health[n]; ok {
			info.Health, info.HealthNote = hh[0], hh[1]
		}
		info.Title = fmt.Sprintf("Disco %d", n)
		if info.Model != "" {
			info.Title = fmt.Sprintf("%s (Disco %d)", info.Model, n)
		}
		out = append(out, info)
	}
	return out
}

func openDevice(dev DeviceInfo) (rawDevice, int64, int, error) {
	h, err := openHandle(dev.Path)
	if err != nil {
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			return nil, 0, 0, errors.New("accesso negato al dispositivo: avvia il programma come amministratore")
		}
		return nil, 0, 0, fmt.Errorf("impossibile aprire il dispositivo: %v", err)
	}
	size := handleSize(h)
	if size == 0 && dev.Kind == "shadow" {
		size = dev.Size
	}
	if size == 0 {
		syscall.CloseHandle(h)
		return nil, 0, 0, errors.New("impossibile leggere la dimensione del dispositivo (è ancora collegato?)")
	}
	if dev.Kind == "volume" {
		// consente di leggere anche gli ultimi settori del volume (es. copia di
		// riserva del settore di avvio NTFS)
		ioctl(h, fsctlAllowExtendedDasdIO, nil, 0)
	}
	return &winDev{h}, size, handleSector(h), nil
}

func checkDestination(dest string, dev *DeviceInfo) error {
	vol := strings.ToUpper(filepath.VolumeName(dest))
	if vol == "" {
		return errors.New("percorso di destinazione non valido")
	}
	if strings.HasPrefix(vol, `\\`) {
		return nil // cartella di rete
	}
	sameMsg := errors.New("la cartella scelta si trova sullo stesso disco che stai analizzando: salvare lì i file potrebbe sovrascrivere proprio i dati da recuperare. Scegli un altro disco o una chiavetta USB")
	if dev == nil {
		return nil
	}
	if dev.Kind == "volume" && strings.EqualFold(vol, dev.Letter) {
		return sameMsg
	}
	for _, a := range volumeDiskNumbers(vol) {
		for _, b := range dev.DiskNumbers {
			if a == b {
				return sameMsg
			}
		}
	}
	return nil
}

func hiddenCmd(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return c
}

func pickFolder(start string) (string, error) {
	script := `[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
$o = New-Object System.Windows.Forms.Form -Property @{TopMost = $true; ShowInTaskbar = $false}
$f = New-Object System.Windows.Forms.FolderBrowserDialog
$f.Description = "Scegli dove salvare i file recuperati (su un disco DIVERSO da quello analizzato)"
$f.ShowNewFolderButton = $true
$f.SelectedPath = '` + strings.ReplaceAll(start, "'", "''") + `'
if ($f.ShowDialog($o) -eq [System.Windows.Forms.DialogResult]::OK) { Write-Output $f.SelectedPath }`
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[i*2:], c)
	}
	enc := base64.StdEncoding.EncodeToString(b)
	out, err := hiddenCmd("powershell.exe", "-NoProfile", "-STA", "-ExecutionPolicy", "Bypass", "-EncodedCommand", enc).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.TrimPrefix(string(out), "\ufeff")), nil
}

func openFolder(path string) {
	exec.Command("explorer.exe", path).Start()
}

func openBrowser(url string) {
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		if base == "" {
			continue
		}
		edge := filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(edge); err == nil {
			if exec.Command(edge, "--app="+url, "--window-size=1320,880").Start() == nil {
				return
			}
		}
	}
	hiddenCmd("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func messageBox(title, text string) {
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(utf16Ptr(text))), uintptr(unsafe.Pointer(utf16Ptr(title))), 0x10)
}

// ensureAdmin riavvia il programma con i permessi di amministratore se servono.
// Restituisce false se il processo corrente deve terminare.
func ensureAdmin() bool {
	r, _, _ := procIsUserAnAdmin.Call()
	if r != 0 {
		return true
	}
	exe, _ := os.Executable()
	ret, _, _ := procShellExecuteW.Call(0, uintptr(unsafe.Pointer(utf16Ptr("runas"))), uintptr(unsafe.Pointer(utf16Ptr(exe))), 0, 0, 1)
	if ret <= 32 {
		messageBox("RecuperaFile", "Per leggere direttamente dischi e chiavette servono i permessi di amministratore.\n\nRiavvia il programma e rispondi \"Sì\" alla richiesta di Windows.")
	}
	return false
}

func defaultDest() string {
	home, _ := os.UserHomeDir()
	var cands []string
	if od := os.Getenv("OneDrive"); od != "" {
		cands = append(cands, filepath.Join(od, "Desktop"))
	}
	cands = append(cands, filepath.Join(home, "Desktop"))
	for _, p := range cands {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return filepath.Join(p, "File recuperati")
		}
	}
	return filepath.Join(home, "File recuperati")
}

func logPath() string {
	return filepath.Join(os.TempDir(), "RecuperaFile.log")
}

// ---------- funzioni aggiuntive (versione 2) ----------

func runPS(script string) ([]byte, error) {
	script = "[Console]::OutputEncoding = [System.Text.Encoding]::UTF8\n" + script
	u := utf16.Encode([]rune(script))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[i*2:], c)
	}
	enc := base64.StdEncoding.EncodeToString(b)
	out, err := hiddenCmd("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", enc).Output()
	return bytes.TrimPrefix(out, []byte("\xef\xbb\xbf")), err
}

func pickFile(kind string, save bool, name string) (string, error) {
	filter := "Tutti i file (*.*)|*.*"
	title := "Scegli un file"
	switch kind {
	case "image":
		filter = "Immagini disco (*.img;*.dd;*.bin;*.raw;*.iso;*.vhd;*.vhdx;*.001)|*.img;*.dd;*.bin;*.raw;*.iso;*.vhd;*.vhdx;*.001|Tutti i file (*.*)|*.*"
		title = "Scegli il file immagine del disco"
	case "imgsave":
		filter = "Immagine disco (*.img)|*.img"
		title = "Salva la copia del disco (su un disco DIVERSO)"
	case "video":
		filter = "Video (*.mp4;*.mov;*.m4v;*.3gp;*.insv)|*.mp4;*.mov;*.m4v;*.3gp;*.insv|Tutti i file (*.*)|*.*"
		title = "Scegli un video"
	}
	dlg := "OpenFileDialog"
	if save {
		dlg = "SaveFileDialog"
	}
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	script := `Add-Type -AssemblyName System.Windows.Forms
$o = New-Object System.Windows.Forms.Form -Property @{TopMost = $true; ShowInTaskbar = $false}
$f = New-Object System.Windows.Forms.` + dlg + `
$f.Filter = ` + q(filter) + `
$f.Title = ` + q(title) + `
$f.FileName = ` + q(name) + `
if ($f.ShowDialog($o) -eq [System.Windows.Forms.DialogResult]::OK) { Write-Output $f.FileName }`
	u := utf16.Encode([]rune("[Console]::OutputEncoding = [System.Text.Encoding]::UTF8\n" + script))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[i*2:], c)
	}
	out, err := hiddenCmd("powershell.exe", "-NoProfile", "-STA", "-ExecutionPolicy", "Bypass", "-EncodedCommand", base64.StdEncoding.EncodeToString(b)).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.TrimPrefix(string(out), "\ufeff")), nil
}

func osVersion() string {
	out, err := hiddenCmd("cmd", "/c", "ver").Output()
	if err != nil {
		return "Windows"
	}
	return strings.TrimSpace(string(out))
}

// ---------- copie shadow (versioni precedenti) ----------

type shadowInfo struct {
	DeviceObject string `json:"DeviceObject"`
	VolumeName   string `json:"VolumeName"`
	Created      string `json:"Created"`
}

func listShadows(letters map[string]string) []DeviceInfo {
	out, err := runPS(`$vols = @{}; Get-CimInstance Win32_Volume | ForEach-Object { $vols[$_.DeviceID] = $_.DriveLetter }
@(Get-CimInstance Win32_ShadowCopy | ForEach-Object { [pscustomobject]@{ DeviceObject = $_.DeviceObject; VolumeName = $vols[$_.VolumeName]; Created = $_.InstallDate.ToString('o') } }) | ConvertTo-Json -Compress`)
	if err != nil {
		return nil
	}
	out = bytes.TrimSpace(out)
	var list []shadowInfo
	if len(out) > 0 && out[0] == '{' {
		var one shadowInfo
		if json.Unmarshal(out, &one) == nil {
			list = append(list, one)
		}
	} else {
		json.Unmarshal(out, &list)
	}
	var devs []DeviceInfo
	for _, s := range list {
		if s.DeviceObject == "" {
			continue
		}
		h, err := openHandle(s.DeviceObject)
		if err != nil {
			continue
		}
		size := handleSize(h)
		syscall.CloseHandle(h)
		t, _ := time.Parse(time.RFC3339Nano, s.Created)
		letter := strings.ToUpper(strings.TrimSpace(s.VolumeName))
		if size == 0 && letter != "" {
			// dimensione del volume originale
			var total uint64
			procGetDiskFreeSpaceEx.Call(uintptr(unsafe.Pointer(utf16Ptr(letter+`\`))), 0, uintptr(unsafe.Pointer(&total)), 0)
			size = int64(total)
		}
		d := DeviceInfo{ID: "shadow:" + s.DeviceObject, Kind: "shadow", Path: s.DeviceObject, Size: size, Letter: letter,
			FS: "NTFS", Created: t.UnixMilli()}
		d.Title = fmt.Sprintf("Versione precedente di %s del %s", letter, t.Local().Format("02/01/2006 15:04"))
		if letter == "" {
			d.Title = "Versione precedente del " + t.Local().Format("02/01/2006 15:04")
		}
		devs = append(devs, d)
	}
	return devs
}

// ---------- salute dei dischi (Windows Storage) ----------

var (
	healthMu    sync.Mutex
	healthCache map[int][2]string
	healthTime  time.Time
)

func diskHealth() map[int][2]string {
	healthMu.Lock()
	defer healthMu.Unlock()
	if healthCache != nil && time.Since(healthTime) < 2*time.Minute {
		return healthCache
	}
	out, err := runPS(`@(Get-PhysicalDisk | ForEach-Object { $c = $_ | Get-StorageReliabilityCounter -ErrorAction SilentlyContinue; [pscustomobject]@{ Id = [int]$_.DeviceId; Health = [string]$_.HealthStatus; Op = [string]($_.OperationalStatus -join ','); ReadErr = $c.ReadErrorsUncorrected; Wear = $c.Wear; Temp = $c.Temperature; Hours = $c.PowerOnHours } }) | ConvertTo-Json -Compress`)
	res := map[int][2]string{}
	if err == nil {
		type rec struct {
			Id      int
			Health  string
			Op      string
			ReadErr *int64
			Wear    *int64
			Temp    *int64
			Hours   *int64
		}
		var list []rec
		out = bytes.TrimSpace(out)
		if len(out) > 0 && out[0] == '{' {
			var one rec
			if json.Unmarshal(out, &one) == nil {
				list = append(list, one)
			}
		} else {
			json.Unmarshal(out, &list)
		}
		for _, r := range list {
			st, notes := "ok", []string{}
			switch strings.ToLower(r.Health) {
			case "warning":
				st = "attenzione"
				notes = append(notes, "Windows segnala problemi su questo disco")
			case "unhealthy":
				st = "guasto"
				notes = append(notes, "Windows segnala il disco come guasto")
			}
			if r.ReadErr != nil && *r.ReadErr > 0 {
				if st == "ok" {
					st = "attenzione"
				}
				notes = append(notes, fmt.Sprintf("%d errori di lettura non corretti", *r.ReadErr))
			}
			if r.Wear != nil && *r.Wear >= 90 {
				if st == "ok" {
					st = "attenzione"
				}
				notes = append(notes, fmt.Sprintf("usura %d%%", *r.Wear))
			}
			if r.Hours != nil && *r.Hours > 0 {
				notes = append(notes, fmt.Sprintf("%d ore di funzionamento", *r.Hours))
			}
			if r.Temp != nil && *r.Temp > 0 {
				notes = append(notes, fmt.Sprintf("%d °C", *r.Temp))
			}
			res[r.Id] = [2]string{st, strings.Join(notes, " · ")}
		}
	}
	healthCache, healthTime = res, time.Now()
	return res
}

// ---------- aggiornamento automatico ----------

func canSelfUpdate() bool { return true }

func installUpdate(newExe string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	bat := filepath.Join(os.TempDir(), "RecuperaFile-aggiorna.cmd")
	pid := os.Getpid()
	script := fmt.Sprintf("@echo off\r\nchcp 65001 >nul\r\n:attesa\r\ntasklist /FI \"PID eq %d\" | find \"%d\" >nul && (timeout /t 1 >nul & goto attesa)\r\nset n=0\r\n:copia\r\ncopy /y \"%s\" \"%s\" >nul || (set /a n+=1 & timeout /t 1 >nul & if %%n%% lss 20 goto copia)\r\nstart \"\" \"%s\"\r\ndel \"%s\"\r\ndel \"%%~f0\"\r\n",
		pid, pid, newExe, exe, exe, newExe)
	if err := os.WriteFile(bat, []byte(script), 0o644); err != nil {
		return err
	}
	return hiddenCmd("cmd.exe", "/c", bat).Start()
}

func openURL(u string) { hiddenCmd("rundll32", "url.dll,FileProtocolHandler", u).Start() }

// syncInstalledVersion aggiorna il numero di versione mostrato in
// Impostazioni > App dopo un aggiornamento fatto dal programma.
func syncInstalledVersion() {
	const key = `HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\RecuperaFile`
	out, err := hiddenCmd("reg", "query", key, "/v", "DisplayVersion").Output()
	if err != nil || strings.Contains(string(out), appVersion) {
		return // non installato con l'installer, oppure già aggiornato
	}
	hiddenCmd("reg", "add", key, "/v", "DisplayVersion", "/t", "REG_SZ", "/d", appVersion, "/f").Run()
}
