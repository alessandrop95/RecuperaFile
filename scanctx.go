package main

import "time"

// ScanCtx viene passato agli analizzatori di file system.
type ScanCtx struct {
	d               *Disk
	part            Partition
	includeExisting bool
	emit            func(*Item)
	progress        func(done, total int64)
	cancelled       func() bool
	phase           func(string)
	// informazioni sul volume compilate dall'analizzatore
	clusterSize int64
	ntfsGeo     *ntfsGeom
	fatGeo      *fatGeom
	exfatGeo    *exfatGeom
}

// Allocator dice se un offset assoluto appartiene a spazio attualmente
// occupato da file esistenti (known=false se l'offset non è coperto).
type Allocator func(abs int64) (allocated bool, known bool)

func dosDateTime(date, tim uint16) time.Time {
	if date == 0 {
		return time.Time{}
	}
	y := int(date>>9) + 1980
	m := time.Month((date >> 5) & 0x0F)
	dd := int(date & 0x1F)
	h := int(tim >> 11)
	mi := int((tim >> 5) & 0x3F)
	s := int(tim&0x1F) * 2
	if m < 1 || m > 12 || dd < 1 || dd > 31 || h > 23 || mi > 59 || s > 59 {
		return time.Time{}
	}
	return time.Date(y, m, dd, h, mi, s, 0, time.Local)
}

func filetime(ft uint64) time.Time {
	if ft == 0 {
		return time.Time{}
	}
	const epochDiff = 116444736000000000
	if ft < epochDiff {
		return time.Time{}
	}
	return time.Unix(0, int64(ft-epochDiff)*100)
}

func bitSet(bm []byte, i int64) bool {
	if i < 0 || i/8 >= int64(len(bm)) {
		return false
	}
	return bm[i/8]&(1<<(uint(i)%8)) != 0
}

// statusFromCounts calcola lo stato in base ai cluster riutilizzati.
func statusFromCounts(used, total int64) string {
	if total == 0 || used == 0 {
		return StOttimo
	}
	if used >= total {
		return StSovrascritto
	}
	return StParziale
}
