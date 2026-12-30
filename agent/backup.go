package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const blkSszGet = 0x1268

// patch replaces bytes in the image, never on the disk.
type patch struct {
	off  int64
	data []byte
}

var errRead = errors.New("Lesefehler auf dem Laufwerk")

var le = binary.LittleEndian

// extent says how much of a disk has to be saved. Without a partition table it understands, that is all of it.
// If a GPT spans a disk with much free space at its end, the image gets the table's second copy right after the last
// partition, so that it also fits on a smaller disk.
func extent(disk io.ReaderAt, size, sector int64) (int64, []patch) {
	head := make([]byte, 2*sector)
	if _, err := disk.ReadAt(head, 0); err != nil || head[510] != 0x55 || head[511] != 0xAA {
		return size, nil
	}
	end, protective := int64(0), -1
	for i := range 4 {
		e := head[446+16*i:][:16]
		start, count := int64(le.Uint32(e[8:])), int64(le.Uint32(e[12:]))
		switch {
		case e[0]&0x7f != 0: // not a partition table, but for example a file system without one
			return size, nil
		case e[4] == 0:
		case e[4] == 0xEE:
			protective = i
		case start == 0 || count == 0 || (start+count)*sector > size:
			return size, nil
		default:
			end = max(end, (start+count)*sector)
		}
	}
	if protective < 0 {
		if end == 0 {
			return size, nil
		}
		return end, nil
	}

	h := bytes.Clone(head[sector:])
	length := int64(le.Uint32(h[12:]))
	if string(h[:8]) != "EFI PART" || length < 92 || length > sector || headerSum(h, length) != le.Uint32(h[16:]) {
		return size, nil
	}
	alt, at := int64(le.Uint64(h[32:])), int64(le.Uint64(h[72:]))
	n, each := int64(le.Uint32(h[80:])), int64(le.Uint32(h[84:]))
	if n < 1 || n > 4096 || each < 128 || each > 4096 || at < 2 || at > size/sector || alt < 2 || alt >= size/sector {
		return size, nil
	}
	table := make([]byte, (n*each+sector-1)/sector*sector)
	if _, err := disk.ReadAt(table, at*sector); err != nil || crc32.ChecksumIEEE(table[:n*each]) != le.Uint32(h[88:]) {
		return size, nil
	}
	for i := range n {
		e := table[i*each:]
		if bytes.Equal(e[:16], zeros[:16]) {
			continue
		}
		last := le.Uint64(e[40:])
		if last >= uint64(size/sector) {
			return size, nil
		}
		end = max(end, int64(last+1)*sector)
	}
	whole := max(end, (alt+1)*sector)
	const mib = 1 << 20
	short := (max(end, at*sector+int64(len(table))) + int64(len(table)) + sector + mib - 1) / mib * mib
	if end == 0 || whole-short < 64*mib {
		return whole, nil
	}
	// my number, the other's number, last usable sector, where the table is, checksum
	newAlt := short/sector - 1
	tableAt := newAlt - int64(len(table))/sector
	le.PutUint64(h[32:], uint64(newAlt))
	le.PutUint64(h[48:], uint64(tableAt-1))
	le.PutUint32(h[16:], headerSum(h, length))
	second := bytes.Clone(h)
	le.PutUint64(second[24:], uint64(newAlt))
	le.PutUint64(second[32:], 1)
	le.PutUint64(second[72:], uint64(tableAt))
	le.PutUint32(second[16:], headerSum(second, length))
	patches := []patch{{sector, h}, {tableAt * sector, table}, {newAlt * sector, second}}
	if le.Uint32(head[446+16*protective+8:]) == 1 {
		count := make([]byte, 4)
		le.PutUint32(count, uint32(min(newAlt, 0xFFFFFFFF)))
		patches = append(patches, patch{int64(446 + 16*protective + 12), count})
	}
	return short, patches
}

func headerSum(h []byte, length int64) uint32 {
	c := bytes.Clone(h[:length])
	clear(c[16:20])
	return crc32.ChecksumIEEE(c)
}

func readPatched(disk io.ReaderAt, p []byte, off int64, patches []patch) error {
	if n, err := disk.ReadAt(p, off); n < len(p) {
		return fmt.Errorf("%w bei %.1f GB: %v", errRead, float64(off)/1e9, err)
	}
	for _, x := range patches {
		if from := x.off - off; from < int64(len(p)) && from+int64(len(x.data)) > 0 {
			copy(p[max(from, 0):], x.data[max(-from, 0):])
		}
	}
	return nil
}

func squeeze(p []byte, level int) []byte {
	var out bytes.Buffer
	z, _ := gzip.NewWriterLevel(&out, level)
	_, _ = z.Write(p)
	_ = z.Close()
	return out.Bytes()
}

// save writes the disk as gzip. Every piece is a gzip member of its own, so all cores can work; gzip joins them when reading.
func save(disk io.ReaderAt, size int64, patches []patch, out io.Writer, done *atomic.Int64) error {
	type piece struct {
		data []byte
		n    int64
		err  error
	}
	empty := squeeze(zeros, gzip.BestCompression)
	order, stop := make(chan chan piece, 6), make(chan struct{})
	defer close(stop)
	go func() {
		defer close(order)
		for off := int64(0); off < size; off += chunk {
			result := make(chan piece, 1)
			select {
			case order <- result: // waits here if the network is the slow part
			case <-stop:
				return
			}
			buf := make([]byte, min(chunk, size-off))
			if err := readPatched(disk, buf, off, patches); err != nil {
				result <- piece{err: err}
				return
			}
			go func() {
				data := empty
				if !bytes.Equal(buf, zeros) {
					data = squeeze(buf, gzip.BestSpeed)
				}
				result <- piece{data: data, n: int64(len(buf))}
			}()
		}
	}()
	for result := range order {
		p := <-result
		if p.err != nil {
			return p.err
		}
		if _, err := out.Write(p.data); err != nil {
			return err
		}
		done.Add(p.n)
	}
	return nil
}

func (a *agent) backup(c command, dev string) error {
	disk, err := os.OpenFile(filepath.Join(dev, c.Target), os.O_RDONLY|syscall.O_EXCL, 0)
	if err != nil {
		return err
	}
	defer disk.Close()
	size, err := disk.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	sector := int32(512)
	if ioctl(disk, blkSszGet, uintptr(unsafe.Pointer(&sector))) != nil || sector < 512 || sector > 65536 {
		sector = 512
	}
	total, patches := extent(disk, size, int64(sector))
	say("sichere %s: %d von %d Bytes", c.Target, total, size)

	r, w := io.Pipe()
	req, err := http.NewRequest("POST", a.url+"/agent/backup", r)
	if err != nil {
		return err
	}
	req.Header.Set("X-Flash-Token", a.token)
	req.Trailer = http.Header{"X-Flash-Sha256": nil}
	var done atomic.Int64
	saved := make(chan error, 1)
	go func() {
		hash := sha256.New()
		err := save(disk, total, patches, io.MultiWriter(w, hash), &done)
		if err == nil {
			req.Trailer.Set("X-Flash-Sha256", hex.EncodeToString(hash.Sum(nil)))
		}
		_ = w.CloseWithError(err) // an error breaks the transfer off, and the server throws the file away
		saved <- err
	}()

	// The server can need a while to store the last data, so there is no time limit for its answer. Reports go on meanwhile.
	quit, quiet := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(quiet)
		for tick := time.NewTicker(time.Second); ; {
			select {
			case <-quit:
				tick.Stop()
				return
			case <-tick.C:
				if n := done.Load(); n < total {
					a.report("reading", n, total)
				} else {
					a.report("syncing", 0, 0)
				}
			}
		}
	}()
	res, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	_ = r.CloseWithError(errors.New("Übertragung zum Server abgebrochen"))
	close(quit)
	<-quiet
	if e := <-saved; errors.Is(e, errRead) || e != nil && err == nil && res.StatusCode == 200 {
		err = e
	}
	if err != nil {
		if res != nil {
			res.Body.Close()
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		var x struct{ Error string }
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&x)
		if x.Error == "" {
			x.Error = "Server antwortet mit " + res.Status
		}
		return errors.New(x.Error)
	}
	say("fertig, Backup ist auf dem Server")
	return nil
}
