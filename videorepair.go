package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Riparazione di video MP4/MOV a cui manca l'indice ("moov"), ad esempio
// quando la registrazione si è interrotta per batteria scarica o il file è
// stato recuperato incompleto. Serve un video sano girato con lo stesso
// dispositivo e le stesse impostazioni, da cui si copiano i parametri del
// codec. Il video ricostruito non ha audio.

type box struct {
	typ       string
	off, size int64 // posizione e dimensione totale
	hdr       int64
}

func readBoxes(r io.ReaderAt, start, end int64) []box {
	var out []box
	pos := start
	for pos+8 <= end {
		h := make([]byte, 16)
		r.ReadAt(h, pos)
		sz := int64(binary.BigEndian.Uint32(h))
		hdr := int64(8)
		if sz == 1 {
			sz = int64(binary.BigEndian.Uint64(h[8:]))
			hdr = 16
		} else if sz == 0 {
			sz = end - pos
		}
		if sz < hdr || !validBoxType(h[4:8]) {
			break
		}
		out = append(out, box{string(h[4:8]), pos, sz, hdr})
		pos += sz
	}
	return out
}

func childBoxes(b []byte) map[string][]byte {
	m := map[string][]byte{}
	for p := 0; p+8 <= len(b); {
		sz := int(binary.BigEndian.Uint32(b[p:]))
		if sz < 8 || p+sz > len(b) {
			break
		}
		t := string(b[p+4 : p+8])
		if _, ok := m[t]; !ok {
			m[t] = b[p : p+sz]
		}
		p += sz
	}
	return m
}

type refVideo struct {
	ftyp      []byte
	stsd      []byte // box completo
	tkhd      []byte
	timescale uint32
	delta     uint32
	codec     string // avc1, hvc1, hev1
	nalLen    int
	hasAudio  bool
	audioMin  int64 // dimensioni dei blocchi audio intercalati (dal riferimento)
	audioMax  int64
	maxSample int64 // fotogramma video più grande del riferimento
}

func parseReference(path string) (*refVideo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, _ := f.Stat()
	rv := &refVideo{}
	var moov []byte
	for _, b := range readBoxes(f, 0, st.Size()) {
		switch b.typ {
		case "ftyp":
			rv.ftyp = make([]byte, b.size)
			f.ReadAt(rv.ftyp, b.off)
		case "moov":
			if b.size > 256<<20 {
				return nil, errors.New("indice del video di riferimento troppo grande")
			}
			moov = make([]byte, b.size-b.hdr)
			f.ReadAt(moov, b.off+b.hdr)
		}
	}
	if moov == nil {
		return nil, errors.New("il video di riferimento non ha un indice valido: scegli un video che si apre correttamente")
	}
	for p := 0; p+8 <= len(moov); {
		sz := int(binary.BigEndian.Uint32(moov[p:]))
		if sz < 8 || p+sz > len(moov) {
			break
		}
		if string(moov[p+4:p+8]) == "trak" {
			trak := moov[p+8 : p+sz]
			tc := childBoxes(trak)
			mdia := childBoxes(tc["mdia"][8:])
			hdlr := mdia["hdlr"]
			if len(hdlr) < 20 {
				p += sz
				continue
			}
			switch string(hdlr[16:20]) {
			case "soun":
				rv.hasAudio = true
				minf := childBoxes(mdia["minf"][8:])
				stbl := childBoxes(minf["stbl"][8:])
				rv.audioMin, rv.audioMax = audioChunkRange(stbl["stsz"], stbl["stsc"])
			case "vide":
				if rv.stsd != nil {
					break
				}
				mdhd := mdia["mdhd"]
				if len(mdhd) >= 32 {
					if mdhd[8] == 1 {
						rv.timescale = binary.BigEndian.Uint32(mdhd[28:])
					} else {
						rv.timescale = binary.BigEndian.Uint32(mdhd[20:])
					}
				}
				rv.tkhd = tc["tkhd"]
				minf := childBoxes(mdia["minf"][8:])
				stbl := childBoxes(minf["stbl"][8:])
				rv.stsd = stbl["stsd"]
				if stts := stbl["stts"]; len(stts) >= 24 {
					rv.delta = binary.BigEndian.Uint32(stts[20:])
				}
				if stsz := stbl["stsz"]; len(stsz) >= 20 {
					fixed := int64(binary.BigEndian.Uint32(stsz[12:]))
					n := int(binary.BigEndian.Uint32(stsz[16:]))
					rv.maxSample = fixed
					for i := 0; i < n && 20+4*i+4 <= len(stsz); i++ {
						if v := int64(binary.BigEndian.Uint32(stsz[20+4*i:])); v > rv.maxSample {
							rv.maxSample = v
						}
					}
				}
				if len(rv.stsd) >= 24 {
					rv.codec = string(rv.stsd[20:24])
					// avcC / hvcC: dimensione del campo lunghezza delle unità NAL
					if i := bytes.Index(rv.stsd, []byte("avcC")); i > 0 && i+9 < len(rv.stsd) {
						rv.nalLen = int(rv.stsd[i+8]&3) + 1
					}
					if i := bytes.Index(rv.stsd, []byte("hvcC")); i > 0 && i+26 < len(rv.stsd) {
						rv.nalLen = int(rv.stsd[i+4+21]&3) + 1
					}
				}
			}
		}
		p += sz
	}
	if rv.stsd == nil || rv.nalLen == 0 {
		return nil, errors.New("il video di riferimento non usa un formato supportato (servono H.264 o H.265)")
	}
	if rv.timescale == 0 || rv.delta == 0 {
		return nil, errors.New("impossibile leggere la frequenza dei fotogrammi dal video di riferimento")
	}
	return rv, nil
}

// audioChunkRange calcola la dimensione minima e massima dei blocchi audio.
func audioChunkRange(stsz, stsc []byte) (int64, int64) {
	if len(stsz) < 20 || len(stsc) < 16 {
		return 0, 0
	}
	fixed := int64(binary.BigEndian.Uint32(stsz[12:]))
	n := int(binary.BigEndian.Uint32(stsz[16:]))
	size := func(i int) int64 {
		if fixed != 0 {
			return fixed
		}
		if 20+4*i+4 > len(stsz) {
			return 0
		}
		return int64(binary.BigEndian.Uint32(stsz[20+4*i:]))
	}
	ne := int(binary.BigEndian.Uint32(stsc[12:]))
	type ent struct{ first, per int }
	var ents []ent
	for i := 0; i < ne && 16+12*i+12 <= len(stsc); i++ {
		ents = append(ents, ent{int(binary.BigEndian.Uint32(stsc[16+12*i:])), int(binary.BigEndian.Uint32(stsc[20+12*i:]))})
	}
	if len(ents) == 0 {
		return 0, 0
	}
	var mn, mx int64 = 1 << 62, 0
	sample := 0
	for chunk, ei := 1, 0; sample < n && chunk < 1<<20; chunk++ {
		for ei+1 < len(ents) && ents[ei+1].first <= chunk {
			ei++
		}
		var cs int64
		for k := 0; k < ents[ei].per && sample < n; k++ {
			cs += size(sample)
			sample++
		}
		if sample < n || cs > 0 { // l'ultimo blocco può essere più corto
			if sample < n {
				if cs < mn {
					mn = cs
				}
			}
			if cs > mx {
				mx = cs
			}
		}
	}
	if mx == 0 {
		return 0, 0
	}
	if mn > mx {
		mn = mx
	}
	return mn, mx
}

type nalInfo struct {
	vcl, first, key, auStart bool
	ok                       bool
}

func classifyNAL(codec string, h []byte) nalInfo {
	if len(h) < 3 || h[0]&0x80 != 0 {
		return nalInfo{}
	}
	if codec == "avc1" || codec == "avc3" {
		t := h[0] & 0x1F
		if t == 0 || (t > 12 && t != 14 && t != 20) || (h[0]>>5) == 0 && (t == 5 || t == 7 || t == 8) {
			return nalInfo{}
		}
		ni := nalInfo{ok: true}
		switch {
		case t == 1 || t == 5:
			ni.vcl, ni.first, ni.key = true, h[1]&0x80 != 0, t == 5
		case t == 6 || t == 7 || t == 8 || t == 9:
			ni.auStart = true
		}
		return ni
	}
	// H.265
	t := (h[0] >> 1) & 0x3F
	if h[1]&0x07 == 0 || h[0]&1 != 0 || t > 40 {
		return nalInfo{}
	}
	ni := nalInfo{ok: true}
	switch {
	case t <= 31:
		if (t > 9 && t < 16) || t > 21 {
			return nalInfo{}
		}
		ni.vcl, ni.first, ni.key = true, h[2]&0x80 != 0, t >= 16 && t <= 21
	case t >= 32 && t <= 35 || t == 39:
		ni.auStart = true
	}
	return ni
}

type vsample struct {
	off, size int64
	key       bool
}

// memReader: lettura del file a finestre in memoria (molte letture piccole).
type memReader struct {
	r     io.ReaderAt
	start int64
	buf   []byte
}

func (m *memReader) get(p int64, n int) []byte {
	if p < m.start || p+int64(n) > m.start+int64(len(m.buf)) {
		m.start = p - 64<<10
		if m.start < 0 {
			m.start = 0
		}
		if cap(m.buf) < 8<<20 {
			m.buf = make([]byte, 8<<20)
		}
		m.buf = m.buf[:8<<20]
		k, _ := m.r.ReadAt(m.buf, m.start)
		m.buf = m.buf[:k]
		if p+int64(n) > m.start+int64(k) {
			return nil
		}
	}
	o := p - m.start
	return m.buf[o : o+int64(n)]
}

// scanSamples individua i fotogrammi video all'interno dei dati (mdat).
func scanSamples(r io.ReaderAt, start, end int64, rv *refVideo, progress func(float64)) []vsample {
	var out []vsample
	nl := int64(rv.nalLen)
	mr := &memReader{r: r, start: -1}
	maxNAL := rv.maxSample * 4
	if maxNAL < 64<<10 {
		maxNAL = 64 << 10
	}
	readNAL := func(p int64) (int64, nalInfo) {
		if p < start || p+nl+3 > end {
			return 0, nalInfo{}
		}
		h := mr.get(p, int(nl+3))
		if h == nil {
			return 0, nalInfo{}
		}
		var ln int64
		for i := int64(0); i < nl; i++ {
			ln = ln<<8 | int64(h[i])
		}
		if ln < 2 || ln > maxNAL || p+nl+ln > end {
			return 0, nalInfo{}
		}
		return ln, classifyNAL(rv.codec, h[nl:nl+3])
	}
	// inizio plausibile di un fotogramma (dopo un blocco audio)
	validStart := func(p int64) bool {
		_, ni := readNAL(p)
		return ni.ok && ((ni.vcl && ni.first) || ni.auStart)
	}
	// chainEnd: fine della sequenza di unità NAL che inizia in p
	chainEnd := func(p int64) int64 {
		for k := 0; k < 64 && p < end; k++ {
			ln, ni := readNAL(p)
			if !ni.ok {
				break
			}
			p += nl + ln
		}
		return p
	}
	var chainOK func(p int64, depth int) bool
	chainOK = func(p int64, depth int) bool {
		e := chainEnd(p)
		if e+rv.audioMax*2+64 >= end || depth == 0 {
			return true // vicino alla fine dei dati
		}
		for g := rv.audioMin / 2; g <= rv.audioMax*2+16; g++ {
			if validStart(e+g) && chainOK(e+g, depth-1) {
				return true
			}
		}
		return false
	}
	pos := start
	var cur *vsample
	curHasVCL := false
	closeCur := func(at int64) {
		if cur != nil && curHasVCL {
			cur.size = at - cur.off
			out = append(out, *cur)
		}
		cur, curHasVCL = nil, false
	}
	lastProg := time.Now()
	for pos < end {
		if time.Since(lastProg) > 300*time.Millisecond {
			progress(float64(pos-start) / float64(end-start))
			lastProg = time.Now()
		}
		ln, ni := readNAL(pos)
		if !ni.ok {
			// dati non video (audio intercalato o dati estranei)
			closeCur(pos)
			found := false
			if rv.audioMax > 0 {
				for g := rv.audioMin / 2; g <= rv.audioMax*2+16 && !found; g++ {
					if validStart(pos+g) && chainOK(pos+g, 2) {
						pos += g
						found = true
					}
				}
			}
			if !found {
				// ricerca libera (più lenta): due unità valide consecutive
				for p := pos + 1; p+nl+3 < end; p++ {
					if !validStart(p) {
						continue
					}
					l1, _ := readNAL(p)
					if _, b := readNAL(p + nl + l1); b.ok || rv.audioMax > 0 && chainOK(p, 2) {
						pos = p
						found = true
						break
					}
				}
			}
			if !found {
				break
			}
			continue
		}
		newAU := (ni.auStart && curHasVCL) || (ni.vcl && ni.first && curHasVCL)
		if newAU {
			closeCur(pos)
		}
		if cur == nil {
			cur = &vsample{off: pos}
		}
		if ni.vcl {
			curHasVCL = true
			if ni.key {
				cur.key = true
			}
		}
		pos += nl + ln
	}
	closeCur(pos)
	return out
}

func be32b(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
func be64b(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }

func mkbox(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	out = append(out, be32b(uint32(n))...)
	out = append(out, typ...)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func fullbox(typ string, ver byte, flags uint32, parts ...[]byte) []byte {
	vf := be32b(flags)
	vf[0] = ver
	return mkbox(typ, append([][]byte{vf}, parts...)...)
}

func buildMoov(rv *refVideo, samples []vsample, mdatPayload int64, firstOff int64, ctts []int) []byte {
	n := uint32(len(samples))
	dur := uint64(n) * uint64(rv.delta)
	matrix := []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0}
	mvhd := fullbox("mvhd", 1, 0, be64b(0), be64b(0), be32b(rv.timescale), be64b(dur), be32b(0x00010000), []byte{1, 0}, make([]byte, 10), matrix, make([]byte, 24), be32b(2))
	var tkhd []byte
	if len(rv.tkhd) >= 92 {
		// si conservano larghezza e altezza del riferimento
		wh := rv.tkhd[len(rv.tkhd)-8:]
		tkhd = fullbox("tkhd", 1, 3, be64b(0), be64b(0), be32b(1), be32b(0), be64b(dur), make([]byte, 8), []byte{0, 0, 0, 0, 0, 0, 0, 0}, matrix, wh)
	} else {
		tkhd = fullbox("tkhd", 1, 3, be64b(0), be64b(0), be32b(1), be32b(0), be64b(dur), make([]byte, 16), matrix, make([]byte, 8))
	}
	mdhd := fullbox("mdhd", 1, 0, be64b(0), be64b(0), be32b(rv.timescale), be64b(dur), []byte{0x55, 0xC4, 0, 0})
	hdlr := fullbox("hdlr", 0, 0, be32b(0), []byte("vide"), make([]byte, 12), []byte("RecuperaFile\x00"))
	vmhd := fullbox("vmhd", 0, 1, make([]byte, 8))
	dinf := mkbox("dinf", fullbox("dref", 0, 0, be32b(1), fullbox("url ", 0, 1)))
	stts := fullbox("stts", 0, 0, be32b(1), be32b(n), be32b(rv.delta))
	var keys [][]byte
	for i, s := range samples {
		if s.key {
			keys = append(keys, be32b(uint32(i+1)))
		}
	}
	stss := fullbox("stss", 0, 0, append([][]byte{be32b(uint32(len(keys)))}, keys...)...)
	stsc := fullbox("stsc", 0, 0, be32b(1), be32b(1), be32b(1), be32b(1))
	sizes := make([]byte, 0, 4*len(samples))
	offs := make([]byte, 0, 8*len(samples))
	for _, s := range samples {
		sizes = append(sizes, be32b(uint32(s.size))...)
		offs = append(offs, be64b(uint64(s.off-firstOff+mdatPayload))...)
	}
	stsz := fullbox("stsz", 0, 0, be32b(0), be32b(n), sizes)
	co64 := fullbox("co64", 0, 0, be32b(n), offs)
	parts := [][]byte{rv.stsd, stts, stss}
	if ctts != nil {
		var ents [][]byte
		cnt := 0
		for i := range ctts {
			cnt++
			if i == len(ctts)-1 || ctts[i+1] != ctts[i] {
				ents = append(ents, be32b(uint32(cnt)), be32b(uint32(ctts[i])*rv.delta))
				cnt = 0
			}
		}
		parts = append(parts, fullbox("ctts", 0, 0, append([][]byte{be32b(uint32(len(ents) / 2))}, ents...)...))
	}
	parts = append(parts, stsc, stsz, co64)
	stbl := mkbox("stbl", parts...)
	minf := mkbox("minf", vmhd, dinf, stbl)
	mdia := mkbox("mdia", mdhd, hdlr, minf)
	trak := mkbox("trak", tkhd, mdia)
	return mkbox("moov", mvhd, trak)
}

// ---------- lavoro di riparazione ----------

type RepairJob struct {
	mu       sync.Mutex
	State    string
	Progress float64
	Message  string
	Output   string
}

var vjob = &RepairJob{State: "idle"}

func (v *RepairJob) snapshot() map[string]any {
	v.mu.Lock()
	defer v.mu.Unlock()
	return map[string]any{"state": v.State, "progress": v.Progress, "message": v.Message, "output": v.Output}
}

func repairVideo(broken, reference, output string, progress func(float64)) (int, bool, error) {
	rv, err := parseReference(reference)
	if err != nil {
		return 0, false, err
	}
	f, err := os.Open(broken)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	st, _ := f.Stat()
	// inizio dei dati: dopo ftyp/free/wide, dentro mdat
	start, end := int64(-1), st.Size()
	for _, b := range readBoxes(f, 0, st.Size()) {
		if b.typ == "mdat" {
			start = b.off + b.hdr
			if b.off+b.size < end && b.size > b.hdr {
				end = b.off + b.size
			}
			break
		}
	}
	if start < 0 {
		// file senza intestazioni (es. recuperato a metà): si analizza tutto
		start = 0
		hb := make([]byte, 64)
		f.ReadAt(hb, 0)
		if i := bytes.Index(hb, []byte("mdat")); i >= 4 {
			start = int64(i + 4)
		}
	}
	samples := scanSamples(f, start, end, rv, progress)
	if len(samples) < 2 {
		return 0, false, errors.New("non sono stati trovati fotogrammi compatibili con il video di riferimento: il riferimento deve provenire dallo stesso dispositivo e con le stesse impostazioni")
	}
	// il primo fotogramma deve essere un fotogramma chiave
	for len(samples) > 0 && !samples[0].key {
		samples = samples[1:]
	}
	if len(samples) < 2 {
		return 0, false, errors.New("nessun fotogramma chiave trovato nel video danneggiato")
	}
	first := samples[0].off
	last := samples[len(samples)-1]
	payload := last.off + last.size - first
	ftyp := rv.ftyp
	if ftyp == nil {
		ftyp = mkbox("ftyp", []byte("isom"), be32b(0x200), []byte("isomiso2avc1mp41"))
	}
	mdatHdr := append(append(be32b(1), "mdat"...), be64b(uint64(payload+16))...)
	moov := buildMoov(rv, samples, int64(len(ftyp)+16), first, presentationOffsets(f, rv, samples))
	out, err := os.Create(output)
	if err != nil {
		return 0, false, err
	}
	defer out.Close()
	out.Write(ftyp)
	out.Write(mdatHdr)
	if _, err := io.Copy(out, io.NewSectionReader(f, first, payload)); err != nil {
		return 0, false, err
	}
	if _, err := out.Write(moov); err != nil {
		return 0, false, err
	}
	return len(samples), rv.hasAudio, out.Sync()
}

func registerRepair(mux *http.ServeMux) {
	mux.HandleFunc("/api/repair/start", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Broken    string `json:"broken"`
			Reference string `json:"reference"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		broken := strings.Trim(strings.TrimSpace(req.Broken), `"`)
		ref := strings.Trim(strings.TrimSpace(req.Reference), `"`)
		if broken == "" || ref == "" {
			writeErr(w, "scegli sia il video danneggiato sia un video di riferimento")
			return
		}
		vjob.mu.Lock()
		if vjob.State == "running" {
			vjob.mu.Unlock()
			writeErr(w, "una riparazione è già in corso")
			return
		}
		ext := filepath.Ext(broken)
		output := strings.TrimSuffix(broken, ext) + " (riparato)" + ".mp4"
		output = uniquePath(output)
		vjob.State, vjob.Progress, vjob.Message, vjob.Output = "running", 0, "", output
		vjob.mu.Unlock()
		go func() {
			n, audio, err := repairVideo(broken, ref, output, func(p float64) {
				vjob.mu.Lock()
				vjob.Progress = p
				vjob.mu.Unlock()
			})
			vjob.mu.Lock()
			defer vjob.mu.Unlock()
			if err != nil {
				os.Remove(output)
				vjob.State, vjob.Message, vjob.Output = "error", err.Error(), ""
				log.Printf("riparazione video: %v", err)
				return
			}
			vjob.State, vjob.Progress = "done", 1
			vjob.Message = fmt.Sprintf("Video ricostruito con %d fotogrammi.", n)
			if audio {
				vjob.Message += " L'audio non può essere ricostruito: il video sarà muto."
			}
		}()
		writeJSON(w, map[string]bool{"ok": true})
	})
}
