package main

import (
	"bytes"
	"errors"
	"io"
	"time"
)

// Verifica dell'integrità di un JPEG decodificando i dati compressi
// (codici di Huffman e struttura dei blocchi), senza ricostruire l'immagine.

// segSrc presenta come flusso continuo una sequenza di tratti del disco.
type segSrc struct {
	r     io.ReaderAt
	segs  []Run // Off fisico, Len
	total int64
	// cache
	cStart int64
	cBuf   []byte
	chunk  int64
}

func newSegSrc(r io.ReaderAt, segs []Run) *segSrc {
	s := &segSrc{r: r, segs: segs, cStart: -1}
	for _, g := range segs {
		s.total += g.Len
	}
	return s
}

func (s *segSrc) phys(i int64) (int64, int64) {
	var base int64
	for _, g := range s.segs {
		if i < base+g.Len {
			return g.Off + (i - base), base + g.Len - i
		}
		base += g.Len
	}
	return -1, 0
}

func (s *segSrc) at(i int64) (byte, bool) {
	if i < 0 || i >= s.total {
		return 0, false
	}
	if s.cStart >= 0 && i >= s.cStart && i < s.cStart+int64(len(s.cBuf)) {
		return s.cBuf[i-s.cStart], true
	}
	p, left := s.phys(i)
	n := s.chunk
	if n == 0 {
		n = 64 << 10
	}
	if n > left {
		n = left
	}
	if cap(s.cBuf) < int(n) {
		s.cBuf = make([]byte, n)
	}
	s.cBuf = s.cBuf[:n]
	s.r.ReadAt(s.cBuf, p)
	s.cStart = i
	return s.cBuf[0], true
}

type huffTable struct {
	maxcode [18]int32
	valptr  [17]int32
	mincode [17]int32
	vals    []byte
	ok      bool
	lut     [512]uint16 // (lunghezza<<8 | valore) per codici fino a 9 bit
}

func buildHuff(counts []byte, vals []byte) huffTable {
	var h huffTable
	h.vals = vals
	code := int32(0)
	k := int32(0)
	for l := 1; l <= 16; l++ {
		n := int32(counts[l-1])
		if n == 0 {
			h.maxcode[l] = -1
		} else {
			h.valptr[l] = k
			h.mincode[l] = code
			code += n
			k += n
			h.maxcode[l] = code - 1
		}
		code <<= 1
	}
	h.maxcode[17] = 0x7FFFFFFF
	h.ok = int(k) <= len(vals)
	if h.ok {
		for l := 1; l <= 9; l++ {
			if h.maxcode[l] < 0 {
				continue
			}
			for c := h.mincode[l]; c <= h.maxcode[l]; c++ {
				v := vals[h.valptr[l]+c-h.mincode[l]]
				shift := uint(9 - l)
				for x := c << shift; x < (c+1)<<shift; x++ {
					if x < 512 {
						h.lut[x] = uint16(l)<<8 | uint16(v)
					}
				}
			}
		}
	}
	return h
}

type jpegComp struct {
	id, h, v, tq int
	td, ta       int
	pred         int
}

type jpegState struct {
	src         *segSrc
	pos         int64 // prossimo byte da leggere
	bits        uint32
	nbits       int
	real        int  // bit realmente letti dal file presenti nel buffer
	marker      byte // marcatore incontrato nei dati compressi
	zeros       int  // byte nulli consecutivi (impossibili in dati JPEG validi)
	dc, ac      [4]*huffTable
	comps       []jpegComp
	scomp       []int // componenti nella scansione corrente
	restart     int
	width       int
	height      int
	hmax        int
	vmax        int
	mcux        int
	mcuy        int
	progressive bool
	curM        int
	// continuità dell'immagine: valore DC della luminanza per colonna di MCU
	dcRow   []int
	dcPrev  []int
	rowDiff []float64 // differenza media tra una riga di MCU e la precedente
	rowPos  []int64
	maxDiff float64 // se > 0: interrompe la decodifica a un salto più grande
	abort   bool
}

var errJPEGData = errors.New("dati JPEG non validi")

func (j *jpegState) readByte() (byte, bool) {
	b, ok := j.src.at(j.pos)
	if ok {
		j.pos++
	}
	return b, ok
}

func (j *jpegState) fill() bool {
	for j.nbits <= 24 {
		if j.marker != 0 {
			j.bits |= 0 // dopo un marcatore si leggono zeri
			j.nbits += 8
			continue
		}
		b, ok := j.readByte()
		if !ok {
			return false
		}
		if b == 0 {
			j.zeros++
			if j.zeros > 48 {
				return false
			}
		} else {
			j.zeros = 0
		}
		if b == 0xFF {
			nb, ok := j.src.at(j.pos)
			if !ok {
				return false
			}
			if nb == 0x00 {
				j.pos++
			} else {
				j.marker = nb
				j.pos--
				j.nbits += 8
				continue
			}
		}
		j.bits |= uint32(b) << uint(24-j.nbits)
		j.nbits += 8
		j.real += 8
	}
	return true
}

func (j *jpegState) getBits(n int) (int32, bool) {
	if n == 0 {
		return 0, true
	}
	if j.nbits < n && !j.fill() {
		return 0, false
	}
	if n > j.real {
		return 0, false // i dati finiscono prima del previsto
	}
	v := int32(j.bits >> uint(32-n))
	j.bits <<= uint(n)
	j.nbits -= n
	j.real -= n
	return v, true
}

func (j *jpegState) decodeHuff(h *huffTable) (int, bool) {
	if j.nbits < 16 {
		j.fill()
	}
	if j.nbits == 0 {
		return 0, false
	}
	peek := j.bits >> 16
	if e := h.lut[peek>>7]; e != 0 {
		l := int(e >> 8)
		if l > j.real {
			return 0, false
		}
		j.bits <<= uint(l)
		j.nbits -= l
		j.real -= l
		return int(e & 0xFF), true
	}
	for l := 10; l <= 16; l++ {
		code := int32(peek >> uint(16-l))
		if h.maxcode[l] >= 0 && code <= h.maxcode[l] && code >= h.mincode[l] {
			idx := h.valptr[l] + code - h.mincode[l]
			if int(idx) >= len(h.vals) || l > j.real {
				return 0, false
			}
			j.bits <<= uint(l)
			j.nbits -= l
			j.real -= l
			return int(h.vals[idx]), true
		}
	}
	return 0, false
}

// noteDC registra il DC della luminanza e, a fine riga, la differenza media
// rispetto alla riga precedente (un salto improvviso indica dati estranei).
func (j *jpegState) noteDC(m, dc int) {
	if j.mcux <= 0 {
		return
	}
	if len(j.dcRow) != j.mcux {
		j.dcRow = make([]int, j.mcux)
	}
	x := m % j.mcux
	j.dcRow[x] = dc
	if x == j.mcux-1 {
		if len(j.dcPrev) == j.mcux {
			sum := 0
			for i := range j.dcRow {
				d := j.dcRow[i] - j.dcPrev[i]
				if d < 0 {
					d = -d
				}
				sum += d
			}
			d := float64(sum) / float64(j.mcux)
			j.rowDiff = append(j.rowDiff, d)
			if j.maxDiff > 0 && d > j.maxDiff {
				j.abort = true
			}
		} else {
			j.rowDiff = append(j.rowDiff, -1)
		}
		j.dcPrev = append(j.dcPrev[:0], j.dcRow...)
	}
}

func medianOf(v []float64) float64 {
	var c []float64
	for _, x := range v {
		if x >= 0 {
			c = append(c, x)
		}
	}
	if len(c) == 0 {
		return 0
	}
	for i := 1; i < len(c); i++ {
		for k := i; k > 0 && c[k] < c[k-1]; k-- {
			c[k], c[k-1] = c[k-1], c[k]
		}
	}
	return c[len(c)/2]
}

func (j *jpegState) resetBits() {
	j.bits, j.nbits, j.marker, j.real = 0, 0, 0, 0
}

// decodeBlock decodifica un blocco 8x8 (scansione sequenziale).
func (j *jpegState) decodeBlock(c *jpegComp) bool {
	if j.dc[c.td] == nil || j.ac[c.ta] == nil || !j.dc[c.td].ok || !j.ac[c.ta].ok {
		return false
	}
	s, ok := j.decodeHuff(j.dc[c.td])
	if !ok || s > 11 {
		return false
	}
	v, ok := j.getBits(s)
	if !ok {
		return false
	}
	if s > 0 {
		if v < 1<<uint(s-1) {
			v = v - (1 << uint(s)) + 1
		}
		c.pred += int(v)
	}
	for k := 1; k < 64; {
		rs, ok := j.decodeHuff(j.ac[c.ta])
		if !ok {
			return false
		}
		r, s := rs>>4, rs&15
		if s == 0 {
			if r == 15 {
				k += 16
				continue
			}
			break
		}
		k += r
		if k > 63 || s > 10 {
			return false
		}
		if _, ok := j.getBits(s); !ok {
			return false
		}
		k++
	}
	return true
}

// jpegResult: esito della verifica.
type jpegResult struct {
	ok        bool
	structure bool  // intestazione valida
	badPos    int64 // posizione (logica) dell'errore
	frac      float64
	endPos    int64 // fine del file (dopo EOI) se trovata
}

// checkJPEG verifica un JPEG presente nei tratti indicati.
func checkJPEG(r io.ReaderAt, segs []Run) jpegResult {
	src := newSegSrc(r, segs)
	j := &jpegState{src: src}
	return j.run(nil)
}

type jpegCheckpoint struct {
	pos     int64
	mcu     int
	preds   []int
	restart int
	scanEnd bool
}

// run decodifica il file. Se cp != nil viene chiamato a ogni riga di MCU con lo
// stato corrente (usato per la ricostruzione dei frammenti).
func (j *jpegState) run(onRow func(mcu int, pos int64)) jpegResult {
	res := jpegResult{badPos: -1}
	b0, _ := j.readByte()
	b1, _ := j.readByte()
	if b0 != 0xFF || b1 != 0xD8 {
		return res
	}
	totalMCU := 0
	done := 0
	for {
		// cerca il marcatore successivo
		b, ok := j.readByte()
		if !ok {
			res.badPos = j.pos
			break
		}
		if b != 0xFF {
			res.badPos = j.pos - 1
			break
		}
		m, ok := j.readByte()
		for ok && m == 0xFF {
			m, ok = j.readByte()
		}
		if !ok {
			break
		}
		if m == 0xD9 {
			res.endPos = j.pos
			if totalMCU > 0 && done >= totalMCU {
				res.ok = true
			}
			break
		}
		if m >= 0xD0 && m <= 0xD7 || m == 0x01 {
			continue
		}
		hi, _ := j.readByte()
		lo, _ := j.readByte()
		ln := int(hi)<<8 | int(lo)
		if ln < 2 {
			res.badPos = j.pos
			break
		}
		segStart := j.pos
		seg := make([]byte, ln-2)
		for i := range seg {
			seg[i], _ = j.readByte()
		}
		switch {
		case m == 0xC0 || m == 0xC1 || m == 0xC2:
			if len(seg) < 6 {
				return res
			}
			j.progressive = m == 0xC2
			j.height = int(seg[1])<<8 | int(seg[2])
			j.width = int(seg[3])<<8 | int(seg[4])
			nc := int(seg[5])
			if nc < 1 || nc > 4 || len(seg) < 6+3*nc || j.width == 0 || j.height == 0 {
				return res
			}
			j.comps = nil
			for i := 0; i < nc; i++ {
				c := jpegComp{id: int(seg[6+3*i]), h: int(seg[7+3*i] >> 4), v: int(seg[7+3*i] & 15), tq: int(seg[8+3*i])}
				if c.h < 1 || c.h > 4 || c.v < 1 || c.v > 4 {
					return res
				}
				if c.h > j.hmax {
					j.hmax = c.h
				}
				if c.v > j.vmax {
					j.vmax = c.v
				}
				j.comps = append(j.comps, c)
			}
			j.mcux = (j.width + 8*j.hmax - 1) / (8 * j.hmax)
			j.mcuy = (j.height + 8*j.vmax - 1) / (8 * j.vmax)
			totalMCU = j.mcux * j.mcuy
			res.structure = true
		case m == 0xC3 || (m >= 0xC5 && m <= 0xCF && m != 0xC8 && m != 0xCC):
			// JPEG lossless/aritmetico: non verificabile, struttura accettata
			res.structure = true
			res.ok = true
			return res
		case m == 0xC4:
			p := 0
			for p+17 <= len(seg) {
				tc, th := int(seg[p]>>4), int(seg[p]&15)
				counts := seg[p+1 : p+17]
				n := 0
				for _, c := range counts {
					n += int(c)
				}
				if p+17+n > len(seg) || th > 3 {
					return res
				}
				h := buildHuff(counts, seg[p+17:p+17+n])
				if tc == 0 {
					j.dc[th] = &h
				} else {
					j.ac[th] = &h
				}
				p += 17 + n
			}
		case m == 0xDD:
			if len(seg) >= 2 {
				j.restart = int(seg[0])<<8 | int(seg[1])
			}
		case m == 0xDA:
			if totalMCU == 0 || len(seg) < 1 {
				return res
			}
			ns := int(seg[0])
			if ns < 1 || ns > 4 || len(seg) < 1+2*ns+3 {
				return res
			}
			j.scomp = nil
			for i := 0; i < ns; i++ {
				id := int(seg[1+2*i])
				for ci := range j.comps {
					if j.comps[ci].id == id {
						j.comps[ci].td = int(seg[2+2*i] >> 4)
						j.comps[ci].ta = int(seg[2+2*i] & 15)
						if j.comps[ci].td > 3 || j.comps[ci].ta > 3 {
							return res
						}
						j.scomp = append(j.scomp, ci)
					}
				}
			}
			if j.progressive {
				// scansioni progressive: si verifica solo la struttura
				end := j.skipEntropy()
				if end < 0 {
					res.badPos = j.pos
					return res
				}
				done = totalMCU
				continue
			}
			_ = segStart
			n, bad := j.decodeScan(totalMCU, onRow)
			done = n
			res.frac = float64(n) / float64(totalMCU)
			if bad >= 0 {
				res.badPos = bad
				return res
			}
		}
	}
	if totalMCU > 0 && !j.progressive {
		res.frac = float64(done) / float64(totalMCU)
	} else if res.ok {
		res.frac = 1
	}
	return res
}

func (j *jpegState) skipEntropy() int64 {
	for {
		b, ok := j.readByte()
		if !ok {
			return -1
		}
		if b != 0xFF {
			continue
		}
		nb, ok := j.src.at(j.pos)
		if !ok {
			return -1
		}
		if nb == 0x00 || (nb >= 0xD0 && nb <= 0xD7) || nb == 0xFF {
			if nb != 0xFF {
				j.pos++
			}
			continue
		}
		j.pos--
		return j.pos
	}
}

// decodeScan decodifica una scansione sequenziale; restituisce il numero di
// MCU validi e la posizione dell'errore (-1 se nessuno).
func (j *jpegState) decodeScan(total int, onRow func(int, int64)) (int, int64) {
	j.resetBits()
	for _, ci := range j.scomp {
		j.comps[ci].pred = 0
	}
	return j.scanFrom(total, 0, onRow)
}

func (j *jpegState) scanUnits(total int) (int, int) {
	if len(j.scomp) == 1 {
		c := j.comps[j.scomp[0]]
		bw := (j.width*c.h/j.hmax + 7) / 8
		bh := (j.height*c.v/j.vmax + 7) / 8
		return bw * bh, bw
	}
	return total, j.mcux
}

func (j *jpegState) scanFrom(total, startM int, onRow func(int, int64)) (int, int64) {
	single := len(j.scomp) == 1
	units := total
	if single {
		c := j.comps[j.scomp[0]]
		bw := (j.width*c.h/j.hmax + 7) / 8
		bh := (j.height*c.v/j.vmax + 7) / 8
		units = bw * bh
		total = units
	}
	rowLen := j.mcux
	if single {
		c := j.comps[j.scomp[0]]
		rowLen = (j.width*c.h/j.hmax + 7) / 8
	}
	for m := startM; m < units; m++ {
		if j.abort {
			return m, j.pos
		}
		j.curM = m
		if j.restart > 0 && m > startM && m%j.restart == 0 {
			// attende un marcatore RST
			if j.marker == 0 {
				// salta i bit di riempimento fino al marcatore
				j.resetBits()
				b, ok := j.readByte()
				if !ok || b != 0xFF {
					return m, j.pos
				}
				nb, ok := j.readByte()
				if !ok || nb < 0xD0 || nb > 0xD7 {
					return m, j.pos
				}
			} else {
				if j.marker < 0xD0 || j.marker > 0xD7 {
					return m, j.pos
				}
				j.pos += 2
			}
			j.resetBits()
		}
		if onRow != nil && rowLen > 0 && m%rowLen == 0 {
			onRow(m, j.pos)
		}
		if single {
			if !j.decodeBlock(&j.comps[j.scomp[0]]) {
				return m, j.pos
			}
		} else {
			for n, ci := range j.scomp {
				c := &j.comps[ci]
				for k := 0; k < c.h*c.v; k++ {
					if !j.decodeBlock(c) {
						return m, j.pos
					}
					if n == 0 && k == 0 {
						j.noteDC(m, c.pred)
					}
				}
			}
		}
	}
	// fine scansione: il marcatore successivo deve seguire subito (dati in più
	// significano che i blocchi decodificati non appartengono a questa immagine)
	j.resetBits()
	for skipped := 0; ; skipped++ {
		b, ok := j.src.at(j.pos)
		if !ok {
			return units, -1
		}
		if b == 0xFF {
			nb, ok := j.src.at(j.pos + 1)
			if ok && nb != 0 && nb != 0xFF && !(nb >= 0xD0 && nb <= 0xD7) {
				return units, -1
			}
		}
		if skipped > 4 && b != 0xFF {
			return units - 1, j.pos
		}
		j.pos++
		if j.pos > j.src.total {
			return units, -1
		}
	}
}

// repairJPEG prova a ricostruire un JPEG diviso in più frammenti: cerca il
// punto in cui i dati smettono di essere validi e, dopo di esso, il tratto
// del disco da cui la decodifica riprende in modo coerente; ripete finché
// l'immagine è completa.
func repairJPEG(r io.ReaderAt, devSize, off, limit, trunc, gran int64, isFree func(int64) bool, budget time.Duration) ([]Run, bool) {
	start := time.Now()
	segs := []Run{{off, limit}}
	logicalStart := func(i int) int64 {
		var l int64
		for k := 0; k < i; k++ {
			l += segs[k].Len
		}
		return l
	}
	for iter := 0; iter < 16; iter++ {
		j := &jpegState{src: newSegSrc(r, segs)}
		var snaps []jpegState
		onRow := func(m int, pos int64) {
			cp := *j
			cp.comps = append([]jpegComp(nil), j.comps...)
			cp.scomp = append([]int(nil), j.scomp...)
			cp.dcRow = append([]int(nil), j.dcRow...)
			cp.dcPrev = append([]int(nil), j.dcPrev...)
			cp.rowDiff = append([]float64(nil), j.rowDiff...)
			cp.src = nil
			snaps = append(snaps, cp)
		}
		res := j.run(onRow)
		if res.ok {
			return trimSegs(segs, res.endPos), true
		}
		if !res.structure || j.progressive || len(snaps) == 0 || res.badPos < 0 || len(j.scomp) != len(j.comps) {
			return nil, false
		}
		if iter == 0 && res.frac < 0.01 && trunc == 0 {
			return nil, false // illeggibile quasi subito: sovrascritta, non frammentata
		}
		if budget <= 0 || time.Since(start) > budget {
			return nil, false
		}
		last := len(segs) - 1
		lstart := logicalStart(last)
		seg := segs[last]
		// posizioni candidate per la fine del frammento corrente (allineate ai cluster)
		toLogical := func(x int64) int64 { return lstart + (x - seg.Off) }
		valid := func(b int64) bool { return b > lstart && b > 1024 && b < lstart+seg.Len }
		var bounds []int64
		if iter == 0 && trunc > 0 {
			bounds = append(bounds, trunc)
		}
		var disc []int
		for ri := 3; ri < len(j.rowDiff) && ri+1 < len(snaps); ri++ {
			med := medianOf(j.rowDiff[:ri])
			if med > 0 && j.rowDiff[ri] >= 1.8*med+8 && snaps[ri].pos < res.badPos && snaps[ri+1].pos > lstart {
				disc = append(disc, ri)
			}
		}
		phys := func(b int64) int64 { return seg.Off + (b - lstart) }
		addRange := func(from, to int64) {
			for x := phys(from)/gran*gran - gran; x <= phys(to)+gran; x += gran {
				if b := toLogical(x); valid(b) {
					bounds = append(bounds, b)
				}
			}
		}
		for k := len(disc) - 1; k >= 0 && k >= len(disc)-4; k-- {
			addRange(snaps[disc[k]].pos, snaps[disc[k]+1].pos)
		}
		bp := phys(res.badPos)
		for x := bp / gran * gran; x > bp-16*gran; x -= gran {
			if b := toLogical(x); valid(b) {
				bounds = append(bounds, b)
			}
		}
		// discontinuità persistente: il frammento non può includere l'altra immagine
		refMed := medianOf(j.rowDiff)
		for _, ri := range disc {
			end := ri + 6
			if end > len(j.rowDiff) {
				end = len(j.rowDiff)
			}
			mb := medianOf(j.rowDiff[:ri])
			if end-ri >= 3 && medianOf(j.rowDiff[ri:end]) > 1.8*mb {
				limitB := snaps[ri+1].pos + gran
				refMed = mb
				var kept []int64
				addRange(snaps[ri].pos, snaps[ri+1].pos)
				for _, b := range bounds {
					if b <= limitB {
						kept = append(kept, b)
					}
				}
				bounds = kept
				break
			}
		}
		total := j.mcux * j.mcuy
		rowLen := j.mcux
		const window = 16 << 20
		zero := make([]byte, 512)
		type cand struct {
			b, x int64
			n    int
		}
		var best *cand
		done := false
	search:
		for _, b := range bounds {
			si := -1
			for i := range snaps {
				if snaps[i].pos <= b {
					si = i
				}
			}
			if si < 0 {
				continue
			}
			pb := phys(b)
			for x := (pb + gran) / gran * gran; x < pb+window && x < devSize; x += gran {
				if time.Since(start) > budget {
					break search
				}
				if isFree != nil && !isFree(x) {
					continue
				}
				head := make([]byte, 512)
				r.ReadAt(head, x)
				if bytes.Equal(head, zero) || strongSig(head[:16]) {
					continue
				}
				l2 := devSize - x
				if l2 > 80<<20 {
					l2 = 80 << 20
				}
				js := snaps[si]
				js.comps = append([]jpegComp(nil), snaps[si].comps...)
				js.dcRow = append([]int(nil), snaps[si].dcRow...)
				js.dcPrev = append([]int(nil), snaps[si].dcPrev...)
				js.rowDiff = append([]float64(nil), snaps[si].rowDiff...)
				nb := len(js.rowDiff)
				trial := append(trimSegs(segs, b), Run{x, l2})
				js.src = newSegSrc(r, trial)
				js.src.chunk = 4096
				if refMed > 0 {
					js.maxDiff = 2.5*refMed + 8
				}
				js.abort = false
				startM := js.curM
				n, bad := js.scanFrom(total, startM, nil)
				smooth := true
				for k := nb; k < len(js.rowDiff); k++ {
					if refMed > 0 && js.rowDiff[k] > 2.5*refMed+8 {
						smooth = false
					}
				}
				if refMed > 0 && nb < len(js.rowDiff) && medianOf(js.rowDiff[nb:]) > 1.6*refMed+4 {
					smooth = false
				}
				if !smooth {
					continue
				}
				if bad < 0 && n >= total {
					// fine dell'immagine: deve seguire subito il marcatore EOI
					p := js.pos
					for k := 0; k < 8; k++ {
						c0, _ := js.src.at(p)
						c1, _ := js.src.at(p + 1)
						if c0 == 0xFF && c1 == 0xD9 {
							segs = trimSegs(trial, p+2)
							done = true
							break search
						}
						if c0 != 0xFF {
							break
						}
						p++
					}
					continue
				}
				// avanzamento parziale coerente: possibile frammento successivo
				// primo proseguimento coerente (il frammento successivo è di solito
				// il più vicino); si continua a cercare una ricostruzione completa
				if rowLen > 0 && n-startM >= 2*rowLen && best == nil {
					best = &cand{b, x, n}
				}
			}
		}
		if done {
			return segs, true
		}
		if best == nil {
			return nil, false
		}
		l2 := devSize - best.x
		if l2 > 80<<20 {
			l2 = 80 << 20
		}
		segs = append(trimSegs(segs, best.b), Run{best.x, l2})
	}
	return nil, false
}

// trimSegs tronca una sequenza di tratti alla lunghezza logica n.
func trimSegs(segs []Run, n int64) []Run {
	var out []Run
	for _, s := range segs {
		if n <= 0 {
			break
		}
		if s.Len > n {
			s.Len = n
		}
		out = append(out, s)
		n -= s.Len
	}
	return out
}
