package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	chunk      = 4 << 20
	blkDiscard = 0x1277
	blkFlsBuf  = 0x1261
)

var zeros = make([]byte, chunk)

type progress func(phase string, done, total int64)

// counter counts the bytes that came over the network, for the progress bar and to notice a cut-off download.
type counter struct {
	r io.Reader
	n atomic.Int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// decompress returns the raw image and a function that reports whether the stream was complete.
func decompress(name string, r io.Reader) (io.Reader, func() error, error) {
	switch {
	case strings.HasSuffix(name, ".gz"):
		z, err := gzip.NewReader(r)
		if err != nil {
			return nil, nil, fmt.Errorf("kein gültiges gzip: %w", err)
		}
		return z, z.Close, nil
	case strings.HasSuffix(name, ".xz"):
		cmd := exec.Command(xzcat[0], xzcat[1:]...)
		cmd.Stdin = r
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		return out, func() error {
			if err := cmd.Wait(); err != nil {
				return errors.New("die xz-Datei ist beschädigt oder unvollständig")
			}
			return nil
		}, nil
	}
	return r, func() error { return nil }, nil
}

var xzcat = []string{"/bin/busybox", "xzcat"}

func ioctl(f *os.File, req uintptr, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, arg); e != 0 {
		return e
	}
	return nil
}

// flash writes the image to the disk and reads all of it back. size is the length of the stream, not of the raw image.
func flash(path, name string, body io.Reader, size int64, report progress) (int64, error) {
	disk, err := os.OpenFile(path, os.O_RDWR|syscall.O_EXCL, 0)
	if err != nil {
		return 0, err
	}
	defer disk.Close()
	capacity, err := disk.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	// An SSD or card that can discard then reads as zeros mostly, and empty parts of the image needn't be written.
	span := [2]uint64{0, uint64(capacity)}
	_ = ioctl(disk, blkDiscard, uintptr(unsafe.Pointer(&span)))

	net := &counter{r: body}
	raw, finish, err := decompress(name, net)
	if err != nil {
		return 0, err
	}
	type part struct {
		data []byte
		n    int
		err  error
	}
	free, full, stop := make(chan []byte, 4), make(chan part, 4), make(chan struct{})
	defer close(stop)
	for range 4 {
		free <- make([]byte, chunk)
	}
	go func() {
		for {
			var buf []byte
			select {
			case buf = <-free:
			case <-stop:
				return
			}
			n, err := io.ReadFull(raw, buf)
			select {
			case full <- part{buf, n, err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	hash, have, total := sha256.New(), make([]byte, chunk), int64(0)
	for {
		p := <-full
		if p.n > 0 {
			hash.Write(p.data[:p.n])
			// Block devices take whole sectors only.
			end := (p.n + 511) / 512 * 512
			clear(p.data[p.n:end])
			if total+int64(end) > capacity {
				return 0, fmt.Errorf("das Image ist größer als das Laufwerk (%.1f GB)", float64(capacity)/1e9)
			}
			skip := false
			if bytes.Equal(p.data[:end], zeros[:end]) {
				if _, err := disk.ReadAt(have[:end], total); err == nil {
					skip = bytes.Equal(have[:end], zeros[:end])
				}
			}
			if !skip {
				if _, err := disk.WriteAt(p.data[:end], total); err != nil {
					return 0, fmt.Errorf("Schreibfehler: %w", err)
				}
			}
			total += int64(p.n)
			report("writing", net.n.Load(), size)
		}
		if p.err == io.EOF || p.err == io.ErrUnexpectedEOF && !strings.HasSuffix(name, ".gz") {
			break
		} else if p.err != nil && p.err != io.ErrUnexpectedEOF {
			return 0, fmt.Errorf("Image nicht lesbar: %w", p.err)
		} else if p.err != nil {
			// ReadFull says "unexpected EOF" for a short last chunk and for a cut-off gzip alike: ask gzip again.
			if _, err := raw.Read(make([]byte, 1)); err != io.EOF {
				return 0, errors.New("die gzip-Datei ist unvollständig")
			}
			break
		}
		free <- p.data
	}
	if err := finish(); err != nil {
		return 0, err
	}
	if _, err := io.Copy(io.Discard, net); err != nil {
		return 0, fmt.Errorf("Übertragung abgebrochen: %w", err)
	}
	if size >= 0 && net.n.Load() != size {
		return 0, fmt.Errorf("Übertragung unvollständig: %d von %d Bytes", net.n.Load(), size)
	}
	if total == 0 {
		return 0, errors.New("das Image ist leer")
	}
	// A larger disk can still have the backup partition table of whatever was on it before.
	if capacity-total >= 2<<20 {
		if _, err := disk.WriteAt(zeros[:1<<20], capacity-1<<20); err != nil {
			return 0, fmt.Errorf("Schreibfehler am Ende: %w", err)
		}
	}
	report("syncing", 0, 0)
	if err := disk.Sync(); err != nil {
		return 0, fmt.Errorf("Schreibfehler: %w", err)
	}

	// Read from the medium, not from memory.
	_ = ioctl(disk, blkFlsBuf, 0)
	_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("3"), 0)
	check := sha256.New()
	for off := int64(0); off < total; {
		n := min(int64(chunk), total-off)
		aligned := (n + 511) / 512 * 512
		if _, err := disk.ReadAt(have[:aligned], off); err != nil && err != io.EOF {
			return 0, fmt.Errorf("Lesefehler bei der Kontrolle: %w", err)
		}
		check.Write(have[:n])
		off += n
		report("verifying", off, total)
	}
	if !bytes.Equal(hash.Sum(nil), check.Sum(nil)) {
		return 0, errors.New("Kontrolle fehlgeschlagen: Auf dem Laufwerk steht etwas anderes als im Image")
	}
	return total, nil
}
