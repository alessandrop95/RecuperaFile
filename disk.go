package main

import (
	"container/list"
	"encoding/binary"
	"sync"
	"sync/atomic"
)

// rawDevice è l'accesso grezzo al dispositivo: letture allineate ai settori.
type rawDevice interface {
	ReadAt(p []byte, off int64) (int, error)
	Close() error
}

const blockSize = 1 << 20 // 1 MiB
const cacheBlocks = 40

// Disk legge un dispositivo in sola lettura, con cache a blocchi e
// tolleranza ai settori danneggiati (vengono letti come zeri).
type Disk struct {
	raw        rawDevice
	Size       int64
	SectorSize int

	mu    sync.Mutex
	cache map[int64]*list.Element
	lru   *list.List

	BadSectors int64
	BytesRead  int64
}

type cblock struct {
	idx  int64
	data []byte
}

func NewDisk(raw rawDevice, size int64, sector int) *Disk {
	if sector <= 0 || sector%512 != 0 {
		sector = 512
	}
	return &Disk{raw: raw, Size: size, SectorSize: sector, cache: map[int64]*list.Element{}, lru: list.New()}
}

func (d *Disk) Close() error { return d.raw.Close() }

// readBlock legge il blocco idx dal dispositivo, gestendo gli errori.
func (d *Disk) readBlock(idx int64) []byte {
	off := idx * blockSize
	n := int64(blockSize)
	if off+n > d.Size {
		n = d.Size - off
	}
	ss := int64(d.SectorSize)
	readLen := (n + ss - 1) / ss * ss
	buf := make([]byte, readLen)
	got, err := d.raw.ReadAt(buf, off)
	if err != nil && int64(got) < n {
		// lettura settore per settore per isolare quelli illeggibili
		for s := int64(got) / ss * ss; s < readLen; s += ss {
			sb := buf[s : s+ss]
			if g, e := d.raw.ReadAt(sb, off+s); e != nil && int64(g) < ss {
				for i := range sb {
					sb[i] = 0
				}
				if off+s < d.Size {
					atomic.AddInt64(&d.BadSectors, 1)
				}
			}
		}
	}
	atomic.AddInt64(&d.BytesRead, n)
	return buf[:n]
}

func (d *Disk) block(idx int64) []byte {
	d.mu.Lock()
	if e, ok := d.cache[idx]; ok {
		d.lru.MoveToFront(e)
		b := e.Value.(*cblock).data
		d.mu.Unlock()
		return b
	}
	d.mu.Unlock()
	data := d.readBlock(idx)
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.cache[idx]; ok {
		return e.Value.(*cblock).data
	}
	e := d.lru.PushFront(&cblock{idx, data})
	d.cache[idx] = e
	for d.lru.Len() > cacheBlocks {
		last := d.lru.Back()
		d.lru.Remove(last)
		delete(d.cache, last.Value.(*cblock).idx)
	}
	return data
}

// ReadAt legge byte arbitrari; oltre la fine del disco restituisce zeri.
func (d *Disk) ReadAt(p []byte, off int64) (int, error) {
	done := 0
	for done < len(p) {
		cur := off + int64(done)
		if cur < 0 || cur >= d.Size {
			for i := done; i < len(p); i++ {
				p[i] = 0
			}
			break
		}
		idx := cur / blockSize
		b := d.block(idx)
		in := int(cur - idx*blockSize)
		if in >= len(b) {
			for i := done; i < len(p); i++ {
				p[i] = 0
			}
			break
		}
		done += copy(p[done:], b[in:])
	}
	return len(p), nil
}

func (d *Disk) bytes(off int64, n int) []byte {
	b := make([]byte, n)
	d.ReadAt(b, off)
	return b
}

// SubReader: vista di una porzione del disco (es. una partizione).
type SubReader struct {
	d    *Disk
	base int64
	size int64
}

func (s *SubReader) ReadAt(p []byte, off int64) (int, error) {
	return s.d.ReadAt(p, s.base+off)
}

func le16(b []byte, o int) uint16 { return binary.LittleEndian.Uint16(b[o:]) }
func le32(b []byte, o int) uint32 { return binary.LittleEndian.Uint32(b[o:]) }
func le64(b []byte, o int) uint64 { return binary.LittleEndian.Uint64(b[o:]) }
func be16(b []byte, o int) uint16 { return binary.BigEndian.Uint16(b[o:]) }
func be32(b []byte, o int) uint32 { return binary.BigEndian.Uint32(b[o:]) }
func be64(b []byte, o int) uint64 { return binary.BigEndian.Uint64(b[o:]) }
