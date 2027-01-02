package main

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// startable says whether the Pi's bootloader finds something to start here: a FAT partition with a config.txt or an
// autoboot.txt in it. It reads the file system itself instead of mounting it, so nothing can be written.
func startable(sys, dev, disk string) bool {
	parts, _ := filepath.Glob(filepath.Join(sys, disk, disk+"*", "partition"))
	names := []string{disk} // a stick without a partition table
	for _, p := range parts {
		names = append(names, filepath.Base(filepath.Dir(p)))
	}
	for _, n := range names {
		f, err := os.Open(filepath.Join(dev, n))
		if err != nil {
			continue
		}
		found := startFiles(f)
		f.Close()
		if found {
			return true
		}
	}
	return false
}

func startFiles(r io.ReaderAt) bool {
	le, b := binary.LittleEndian, make([]byte, 512)
	if _, err := r.ReadAt(b, 0); err != nil || b[510] != 0x55 || b[511] != 0xAA {
		return false
	}
	sector, perCluster := int64(le.Uint16(b[11:])), int64(b[13])
	reserved, fats, entries := int64(le.Uint16(b[14:])), int64(b[16]), int64(le.Uint16(b[17:]))
	if sector < 512 || sector > 4096 || sector&(sector-1) != 0 || perCluster == 0 || perCluster&(perCluster-1) != 0 ||
		reserved == 0 || fats < 1 || fats > 2 {
		return false
	}
	look := func(off, size int64) (found, end bool) {
		d := make([]byte, size)
		if _, err := r.ReadAt(d, off); err != nil {
			return false, true
		}
		for ; len(d) >= 32; d = d[32:] {
			if d[0] == 0 {
				return false, true
			}
			name := strings.ToUpper(string(d[:11]))
			if d[11]&0x18 == 0 && (name == "CONFIG  TXT" || name == "AUTOBOOTTXT") { // neither a label nor a folder
				return true, true
			}
		}
		return false, false
	}
	if size := int64(le.Uint16(b[22:])); size != 0 { // FAT12 and FAT16: the main folder has a fixed place
		found, _ := look((reserved+fats*size)*sector, entries*32)
		return found
	}
	table, cluster := int64(le.Uint32(b[36:])), int64(le.Uint32(b[44:]))
	if table == 0 {
		return false
	}
	for range 1000 { // the folder is a chain of clusters
		if cluster < 2 || cluster >= 0x0ffffff7 {
			return false
		}
		if found, end := look((reserved+fats*table+(cluster-2)*perCluster)*sector, perCluster*sector); end {
			return found
		}
		next := make([]byte, 4)
		if _, err := r.ReadAt(next, reserved*sector+cluster*4); err != nil {
			return false
		}
		cluster = int64(le.Uint32(next) & 0x0fffffff)
	}
	return false
}
