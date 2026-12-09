package main

import (
	"bytes"
	"io"
	"sort"
)

// Ordine di visualizzazione dei fotogrammi H.264 (necessario quando il video
// usa fotogrammi B, che vengono memorizzati in un ordine diverso da quello in
// cui si vedono).

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) u(n int) (uint32, bool) {
	var v uint32
	for i := 0; i < n; i++ {
		if r.pos >= len(r.b)*8 {
			return 0, false
		}
		bit := (r.b[r.pos/8] >> (7 - uint(r.pos%8))) & 1
		v = v<<1 | uint32(bit)
		r.pos++
	}
	return v, true
}

func (r *bitReader) ue() (uint32, bool) {
	z := 0
	for {
		b, ok := r.u(1)
		if !ok || z > 31 {
			return 0, false
		}
		if b == 1 {
			break
		}
		z++
	}
	v, ok := r.u(z)
	return (1 << uint(z)) - 1 + v, ok
}

func (r *bitReader) se() (int32, bool) {
	v, ok := r.ue()
	if v&1 == 1 {
		return int32((v + 1) / 2), ok
	}
	return -int32(v / 2), ok
}

func unescapeRBSP(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

type h264SPS struct {
	log2MaxFrameNum int
	pocType         int
	log2MaxPocLsb   int
	frameMbsOnly    bool
	sepColour       bool
}

func parseH264SPS(nal []byte) (*h264SPS, bool) {
	r := &bitReader{b: unescapeRBSP(nal[1:])}
	prof, _ := r.u(8)
	r.u(16)
	r.ue()
	s := &h264SPS{}
	switch prof {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		cf, _ := r.ue()
		if cf == 3 {
			v, _ := r.u(1)
			s.sepColour = v == 1
		}
		r.ue()
		r.ue()
		r.u(1)
		if m, _ := r.u(1); m == 1 {
			n := 8
			if cf == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if p, _ := r.u(1); p == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := int32(8), int32(8)
					for j := 0; j < size; j++ {
						if next != 0 {
							d, ok := r.se()
							if !ok {
								return nil, false
							}
							next = (last + d + 256) % 256
						}
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
	}
	v, ok := r.ue()
	s.log2MaxFrameNum = int(v) + 4
	pt, _ := r.ue()
	s.pocType = int(pt)
	switch pt {
	case 0:
		v, _ := r.ue()
		s.log2MaxPocLsb = int(v) + 4
	case 1:
		return s, false // non supportato
	}
	r.ue()
	r.u(1)
	r.ue()
	r.ue()
	fm, ok2 := r.u(1)
	s.frameMbsOnly = fm == 1
	return s, ok && ok2
}

// spsFromAvcC estrae il primo SPS dalla configurazione del riferimento.
func spsFromStsd(stsd []byte) []byte {
	i := bytes.Index(stsd, []byte("avcC"))
	if i < 0 || i+12 > len(stsd) {
		return nil
	}
	c := stsd[i+4:]
	if len(c) < 8 || c[5]&0x1F == 0 {
		return nil
	}
	l := int(c[6])<<8 | int(c[7])
	if 8+l > len(c) {
		return nil
	}
	return c[8 : 8+l]
}

// presentationOffsets calcola gli scostamenti di composizione (ctts) in
// numero di fotogrammi; nil se l'ordine coincide o non è determinabile.
func presentationOffsets(r io.ReaderAt, rv *refVideo, samples []vsample) []int {
	if rv.codec == "hvc1" || rv.codec == "hev1" {
		return hevcPOCOffsets(r, rv, samples)
	}
	if rv.codec != "avc1" && rv.codec != "avc3" {
		return nil
	}
	spsNAL := spsFromStsd(rv.stsd)
	if spsNAL == nil {
		return nil
	}
	sps, ok := parseH264SPS(spsNAL)
	if !ok || sps.pocType != 0 {
		return nil
	}
	nl := int64(rv.nalLen)
	type fr struct {
		idx int
		gop int
		poc int
	}
	var frames []fr
	gop := -1
	prevMsb, prevLsb := 0, 0
	maxLsb := 1 << uint(sps.log2MaxPocLsb)
	for i, s := range samples {
		// prima unità VCL del fotogramma
		p := s.off
		var hdr []byte
		for p < s.off+s.size {
			h := make([]byte, nl+40)
			r.ReadAt(h, p)
			var ln int64
			for k := int64(0); k < nl; k++ {
				ln = ln<<8 | int64(h[k])
			}
			t := h[nl] & 0x1F
			if t == 1 || t == 5 {
				hdr = h[nl:]
				break
			}
			p += nl + ln
			if ln <= 0 {
				break
			}
		}
		if hdr == nil {
			return nil
		}
		idr := hdr[0]&0x1F == 5
		refIdc := hdr[0] >> 5
		br := &bitReader{b: unescapeRBSP(hdr[1:])}
		br.ue()
		br.ue()
		br.ue()
		if sps.sepColour {
			br.u(2)
		}
		br.u(sps.log2MaxFrameNum)
		if !sps.frameMbsOnly {
			if f, _ := br.u(1); f == 1 {
				br.u(1)
			}
		}
		if idr {
			br.ue()
			gop++
			prevMsb, prevLsb = 0, 0
		}
		lsbU, ok := br.u(sps.log2MaxPocLsb)
		if !ok {
			return nil
		}
		lsb := int(lsbU)
		msb := prevMsb
		if lsb < prevLsb && prevLsb-lsb >= maxLsb/2 {
			msb = prevMsb + maxLsb
		} else if lsb > prevLsb && lsb-prevLsb > maxLsb/2 {
			msb = prevMsb - maxLsb
		}
		if refIdc != 0 {
			prevMsb, prevLsb = msb, lsb
		}
		if gop < 0 {
			gop = 0
		}
		frames = append(frames, fr{i, gop, msb + lsb})
	}
	sorted := append([]fr(nil), frames...)
	sort.SliceStable(sorted, func(a, b int) bool {
		if sorted[a].gop != sorted[b].gop {
			return sorted[a].gop < sorted[b].gop
		}
		return sorted[a].poc < sorted[b].poc
	})
	rank := make([]int, len(frames))
	for k, f := range sorted {
		rank[f.idx] = k
	}
	same := true
	shift := 0
	for i := range rank {
		if rank[i] != i {
			same = false
		}
		if i-rank[i] > shift {
			shift = i - rank[i]
		}
	}
	if same {
		return nil
	}
	off := make([]int, len(rank))
	for i := range rank {
		off[i] = rank[i] - i + shift
	}
	return off
}

// ---------- H.265 ----------

type hevcParams struct {
	log2MaxPocLsb  int
	sepColour      bool
	depSlices      bool
	outputFlag     bool
	extraSliceBits int
}

func hevcArrays(stsd []byte) map[int][]byte {
	i := bytes.Index(stsd, []byte("hvcC"))
	if i < 0 || i+4+23 > len(stsd) {
		return nil
	}
	c := stsd[i+4:]
	n := int(c[22])
	p := 23
	out := map[int][]byte{}
	for a := 0; a < n && p+3 <= len(c); a++ {
		typ := int(c[p] & 0x3F)
		cnt := int(c[p+1])<<8 | int(c[p+2])
		p += 3
		for k := 0; k < cnt && p+2 <= len(c); k++ {
			l := int(c[p])<<8 | int(c[p+1])
			p += 2
			if p+l > len(c) {
				return out
			}
			if _, ok := out[typ]; !ok {
				out[typ] = c[p : p+l]
			}
			p += l
		}
	}
	return out
}

func parseHEVCParams(stsd []byte) (*hevcParams, bool) {
	arr := hevcArrays(stsd)
	sps, pps := arr[33], arr[34]
	if len(sps) < 4 || len(pps) < 3 {
		return nil, false
	}
	hp := &hevcParams{}
	r := &bitReader{b: unescapeRBSP(sps[2:])}
	r.u(4)
	msl, _ := r.u(3)
	r.u(1)
	// profile_tier_level
	r.u(88)
	r.u(8)
	var subProf, subLevel [8]bool
	for i := 0; i < int(msl); i++ {
		a, _ := r.u(1)
		b, _ := r.u(1)
		subProf[i], subLevel[i] = a == 1, b == 1
	}
	if msl > 0 {
		for i := int(msl); i < 8; i++ {
			r.u(2)
		}
	}
	for i := 0; i < int(msl); i++ {
		if subProf[i] {
			r.u(88)
		}
		if subLevel[i] {
			r.u(8)
		}
	}
	r.ue()
	cf, _ := r.ue()
	if cf == 3 {
		v, _ := r.u(1)
		hp.sepColour = v == 1
	}
	r.ue()
	r.ue()
	if cw, _ := r.u(1); cw == 1 {
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	r.ue()
	r.ue()
	v, ok := r.ue()
	hp.log2MaxPocLsb = int(v) + 4
	pr := &bitReader{b: unescapeRBSP(pps[2:])}
	pr.ue()
	pr.ue()
	d, _ := pr.u(1)
	o, _ := pr.u(1)
	e, ok2 := pr.u(3)
	hp.depSlices, hp.outputFlag, hp.extraSliceBits = d == 1, o == 1, int(e)
	return hp, ok && ok2 && hp.log2MaxPocLsb <= 16
}

func hevcPOCOffsets(r io.ReaderAt, rv *refVideo, samples []vsample) []int {
	hp, ok := parseHEVCParams(rv.stsd)
	if !ok {
		return nil
	}
	nl := int64(rv.nalLen)
	maxLsb := 1 << uint(hp.log2MaxPocLsb)
	type fr struct{ idx, gop, poc int }
	var frames []fr
	gop := -1
	prevMsb, prevLsb := 0, 0
	for i, s := range samples {
		var hdr []byte
		for p := s.off; p < s.off+s.size; {
			h := make([]byte, nl+40)
			r.ReadAt(h, p)
			var ln int64
			for k := int64(0); k < nl; k++ {
				ln = ln<<8 | int64(h[k])
			}
			t := (h[nl] >> 1) & 0x3F
			if t <= 21 && h[nl+2]&0x80 != 0 {
				hdr = h[nl:]
				break
			}
			if ln <= 0 {
				break
			}
			p += nl + ln
		}
		if hdr == nil {
			return nil
		}
		t := int((hdr[0] >> 1) & 0x3F)
		tid := int(hdr[1]&7) - 1
		br := &bitReader{b: unescapeRBSP(hdr[2:])}
		br.u(1) // first_slice_segment_in_pic_flag
		if t >= 16 && t <= 23 {
			br.u(1)
		}
		br.ue()
		br.u(hp.extraSliceBits)
		br.ue()
		if hp.outputFlag {
			br.u(1)
		}
		if hp.sepColour {
			br.u(2)
		}
		poc := 0
		if t == 19 || t == 20 { // IDR
			gop++
			prevMsb, prevLsb = 0, 0
		} else {
			lsbU, ok := br.u(hp.log2MaxPocLsb)
			if !ok {
				return nil
			}
			lsb := int(lsbU)
			msb := prevMsb
			if lsb < prevLsb && prevLsb-lsb >= maxLsb/2 {
				msb = prevMsb + maxLsb
			} else if lsb > prevLsb && lsb-prevLsb > maxLsb/2 {
				msb = prevMsb - maxLsb
			}
			poc = msb + lsb
			// aggiorna il riferimento solo per immagini di livello temporale 0 non "di passaggio"
			if tid == 0 && !(t <= 14 && t%2 == 0) && !(t >= 6 && t <= 9) {
				prevMsb, prevLsb = msb, lsb
			}
		}
		if gop < 0 {
			gop = 0
		}
		frames = append(frames, fr{i, gop, poc})
	}
	sorted := append([]fr(nil), frames...)
	sort.SliceStable(sorted, func(a, b int) bool {
		if sorted[a].gop != sorted[b].gop {
			return sorted[a].gop < sorted[b].gop
		}
		return sorted[a].poc < sorted[b].poc
	})
	rank := make([]int, len(frames))
	for k, f := range sorted {
		rank[f.idx] = k
	}
	shift, same := 0, true
	for i := range rank {
		if rank[i] != i {
			same = false
		}
		if i-rank[i] > shift {
			shift = i - rank[i]
		}
	}
	if same {
		return nil
	}
	off := make([]int, len(rank))
	for i := range rank {
		off[i] = rank[i] - i + shift
	}
	return off
}
