package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Lettura di file immagine disco: raw (.img .dd .bin .raw .iso), VHD e VHDX.

type imageDev struct {
	f       *os.File
	size    int64
	readAt  func(p []byte, off int64) (int, error)
	format  string
	warning string
}

func (d *imageDev) ReadAt(p []byte, off int64) (int, error) { return d.readAt(p, off) }
func (d *imageDev) Close() error                            { return d.f.Close() }

func guidLE(s string) []byte {
	s = strings.ReplaceAll(s, "-", "")
	var b [16]byte
	for i := 0; i < 16; i++ {
		fmt.Sscanf(s[2*i:2*i+2], "%02x", &b[i])
	}
	// i primi tre campi sono memorizzati little-endian
	b[0], b[1], b[2], b[3] = b[3], b[2], b[1], b[0]
	b[4], b[5] = b[5], b[4]
	b[6], b[7] = b[7], b[6]
	return b[:]
}

func openImage(path string) (*imageDev, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	fsize := st.Size()
	head := make([]byte, 512)
	f.ReadAt(head, 0)
	d := &imageDev{f: f}
	if bytes.HasPrefix(head, []byte("vhdxfile")) {
		if err := d.initVHDX(); err != nil {
			f.Close()
			return nil, err
		}
		return d, nil
	}
	if fsize >= 512 {
		foot := make([]byte, 512)
		f.ReadAt(foot, fsize-512)
		if !bytes.HasPrefix(foot, []byte("conectix")) {
			// VHD con piè di pagina da 511 byte (vecchie versioni)
			f.ReadAt(foot[:511], fsize-511)
			if !bytes.HasPrefix(foot, []byte("conectix")) {
				foot = nil
			}
		}
		if foot != nil {
			if err := d.initVHD(foot); err != nil {
				f.Close()
				return nil, err
			}
			return d, nil
		}
	}
	d.format = "immagine raw"
	d.size = fsize
	d.readAt = f.ReadAt
	return d, nil
}

func (d *imageDev) initVHD(foot []byte) error {
	typ := binary.BigEndian.Uint32(foot[60:])
	d.size = int64(binary.BigEndian.Uint64(foot[48:]))
	switch typ {
	case 2:
		d.format = "VHD fisso"
		d.readAt = func(p []byte, off int64) (int, error) {
			return readClamped(d.f, p, off, d.size)
		}
		return nil
	case 3, 4:
		d.format = "VHD dinamico"
		if typ == 4 {
			d.format = "VHD differenziale"
			d.warning = "VHD differenziale: i dati del disco padre non sono inclusi"
		}
		dynOff := int64(binary.BigEndian.Uint64(foot[16:]))
		dh := make([]byte, 1024)
		d.f.ReadAt(dh, dynOff)
		if !bytes.HasPrefix(dh, []byte("cxsparse")) {
			return errors.New("intestazione VHD dinamico non valida")
		}
		batOff := int64(binary.BigEndian.Uint64(dh[16:]))
		n := int(binary.BigEndian.Uint32(dh[28:]))
		bs := int64(binary.BigEndian.Uint32(dh[32:]))
		if bs == 0 || n <= 0 || n > 1<<24 {
			return errors.New("tabella VHD non valida")
		}
		raw := make([]byte, n*4)
		d.f.ReadAt(raw, batOff)
		bat := make([]uint32, n)
		for i := range bat {
			bat[i] = binary.BigEndian.Uint32(raw[i*4:])
		}
		bmSize := ((bs/512+7)/8 + 511) / 512 * 512
		d.readAt = func(p []byte, off int64) (int, error) {
			done := 0
			for done < len(p) {
				cur := off + int64(done)
				blk := cur / bs
				in := cur % bs
				n := int64(len(p) - done)
				if n > bs-in {
					n = bs - in
				}
				seg := p[done : done+int(n)]
				if blk >= int64(len(bat)) || bat[blk] == 0xFFFFFFFF || cur >= d.size {
					for i := range seg {
						seg[i] = 0
					}
				} else if _, err := d.f.ReadAt(seg, int64(bat[blk])*512+bmSize+in); err != nil {
					return done, err
				}
				done += int(n)
			}
			return done, nil
		}
		return nil
	}
	return fmt.Errorf("tipo di VHD non supportato (%d)", typ)
}

func readClamped(f *os.File, p []byte, off, size int64) (int, error) {
	if off >= size {
		for i := range p {
			p[i] = 0
		}
		return len(p), nil
	}
	n := len(p)
	if int64(n) > size-off {
		n = int(size - off)
	}
	got, err := f.ReadAt(p[:n], off)
	for i := n; i < len(p); i++ {
		p[i] = 0
	}
	if err != nil && got < n {
		return got, err
	}
	return len(p), nil
}

func (d *imageDev) initVHDX() error {
	d.format = "VHDX"
	var best []byte
	var bestSeq uint64
	for _, o := range []int64{64 << 10, 128 << 10} {
		h := make([]byte, 4096)
		d.f.ReadAt(h, o)
		if string(h[0:4]) == "head" {
			if s := binary.LittleEndian.Uint64(h[8:]); best == nil || s > bestSeq {
				best, bestSeq = h, s
			}
		}
	}
	if best == nil {
		return errors.New("intestazione VHDX non valida")
	}
	var rt []byte
	for _, o := range []int64{192 << 10, 256 << 10} {
		r := make([]byte, 64<<10)
		d.f.ReadAt(r, o)
		if string(r[0:4]) == "regi" {
			rt = r
			break
		}
	}
	if rt == nil {
		return errors.New("tabella delle regioni VHDX non valida")
	}
	batGUID := guidLE("2DC27766-F623-4200-9D64-115E9BFD4A08")
	metaGUID := guidLE("8B7CA206-4790-4B9A-B8FE-575F050F886E")
	var batOff, metaOff int64
	var batLen int64
	cnt := int(binary.LittleEndian.Uint32(rt[8:]))
	for i := 0; i < cnt && 16+32*i+32 <= len(rt); i++ {
		e := rt[16+32*i:]
		switch {
		case bytes.Equal(e[:16], batGUID):
			batOff = int64(binary.LittleEndian.Uint64(e[16:]))
			batLen = int64(binary.LittleEndian.Uint32(e[24:]))
		case bytes.Equal(e[:16], metaGUID):
			metaOff = int64(binary.LittleEndian.Uint64(e[16:]))
		}
	}
	if batOff == 0 || metaOff == 0 {
		return errors.New("regioni VHDX mancanti")
	}
	md := make([]byte, 64<<10)
	d.f.ReadAt(md, metaOff)
	if string(md[0:8]) != "metadata" {
		return errors.New("metadati VHDX non validi")
	}
	var blockSize, lss uint32 = 0, 512
	hasParent := false
	ents := int(binary.LittleEndian.Uint16(md[10:]))
	for i := 0; i < ents && 32+32*i+32 <= len(md); i++ {
		e := md[32+32*i:]
		off := int64(binary.LittleEndian.Uint32(e[16:]))
		val := make([]byte, 16)
		d.f.ReadAt(val, metaOff+off)
		switch {
		case bytes.Equal(e[:16], guidLE("CAA16737-FA36-4D43-B3B6-33F0AA44E76B")):
			blockSize = binary.LittleEndian.Uint32(val)
			hasParent = binary.LittleEndian.Uint32(val[4:])&2 != 0
		case bytes.Equal(e[:16], guidLE("2FA54224-CD1B-4876-B211-5DBED83BF4B8")):
			d.size = int64(binary.LittleEndian.Uint64(val))
		case bytes.Equal(e[:16], guidLE("8141BF1D-A96F-4709-BA47-F233A8FAAB5F")):
			lss = binary.LittleEndian.Uint32(val)
		}
	}
	if blockSize == 0 || d.size == 0 {
		return errors.New("parametri VHDX non validi")
	}
	if hasParent {
		d.warning = "VHDX differenziale: i dati del disco padre non sono inclusi"
	}
	chunkRatio := int64((1 << 23) * int64(lss) / int64(blockSize))
	rawBat := make([]byte, batLen)
	d.f.ReadAt(rawBat, batOff)
	bs := int64(blockSize)
	d.readAt = func(p []byte, off int64) (int, error) {
		done := 0
		for done < len(p) {
			cur := off + int64(done)
			blk := cur / bs
			in := cur % bs
			n := int64(len(p) - done)
			if n > bs-in {
				n = bs - in
			}
			seg := p[done : done+int(n)]
			idx := blk + blk/chunkRatio
			var ent uint64
			if (idx+1)*8 <= int64(len(rawBat)) {
				ent = binary.LittleEndian.Uint64(rawBat[idx*8:])
			}
			state := ent & 7
			fo := int64(ent>>20) << 20
			if (state == 6 || state == 7) && cur < d.size {
				if _, err := d.f.ReadAt(seg, fo+in); err != nil {
					return done, err
				}
			} else {
				for i := range seg {
					seg[i] = 0
				}
			}
			done += int(n)
		}
		return done, nil
	}
	return nil
}

func imageExtOK(path string) bool {
	l := strings.ToLower(path)
	for _, e := range []string{".img", ".dd", ".bin", ".raw", ".iso", ".vhd", ".vhdx", ".001", ".dmg", ".image"} {
		if strings.HasSuffix(l, e) {
			return true
		}
	}
	return false
}

// imageDevice prepara la descrizione di un file immagine come dispositivo.
func imageDevice(path string) (DeviceInfo, error) {
	d, err := openImage(path)
	if err != nil {
		return DeviceInfo{}, err
	}
	defer d.Close()
	name := path
	if i := strings.LastIndexAny(path, `\/`); i >= 0 {
		name = path[i+1:]
	}
	info := DeviceInfo{ID: "file:" + path, Kind: "image", Title: name, Size: d.size, Path: path, FS: d.format, Model: d.warning}
	return info, nil
}
