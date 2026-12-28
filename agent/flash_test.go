package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func image(n int) []byte {
	b := make([]byte, n)
	rand.Read(b[:n/3])
	rand.Read(b[n-1000:])
	return b
}

func disk(t *testing.T, size int) string {
	p := filepath.Join(t.TempDir(), "disk")
	junk := bytes.Repeat([]byte{0xAA}, size) // what was on it before
	if err := os.WriteFile(p, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func gz(b []byte) []byte {
	var o bytes.Buffer
	w := gzip.NewWriter(&o)
	w.Write(b)
	w.Close()
	return o.Bytes()
}

func run(p, name string, b []byte) (int64, error) {
	return flash(p, name, bytes.NewReader(b), int64(len(b)), func(string, int64, int64) {})
}

func TestFlash(t *testing.T) {
	xzcat = []string{"xz", "-dc"}
	for _, n := range []int{chunk*3 + 512*7, chunk * 2, chunk + 100} {
		img := image(n)
		cmd := exec.Command("xz", "-0", "-c")
		cmd.Stdin = bytes.NewReader(img)
		xz, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range map[string][]byte{"a.img": img, "a.img.gz": gz(img), "a.img.xz": xz} {
			p := disk(t, 20<<20)
			got, err := run(p, name, b)
			if err != nil || got != int64(n) {
				t.Fatalf("%s %d: %d, %v", name, n, got, err)
			}
			d, _ := os.ReadFile(p)
			if !bytes.Equal(d[:n], img) {
				t.Fatalf("%s %d: contents differ", name, n)
			}
			if d[15<<20+5] != 0xAA || !bytes.Equal(d[19<<20:], make([]byte, 1<<20)) {
				t.Fatalf("%s: end of disk", name)
			}
		}
	}
}

func TestBad(t *testing.T) {
	xzcat = []string{"xz", "-dc"}
	img := image(chunk * 2)
	z := gz(img)
	broken := bytes.Clone(z)
	broken[len(broken)-6] ^= 1
	for name, c := range map[string]struct {
		file string
		data []byte
		disk int
	}{
		"cut gzip":     {"a.img.gz", z[:len(z)-5000], 20 << 20},
		"cut trailer":  {"a.img.gz", z[:len(z)-4], 20 << 20},
		"bad checksum": {"a.img.gz", broken, 20 << 20},
		"no gzip":      {"a.img.gz", img, 20 << 20},
		"no xz":        {"a.img.xz", img, 20 << 20},
		"disk small":   {"a.img", img, 5 << 20},
		"empty":        {"a.img", nil, 5 << 20},
	} {
		if _, err := run(disk(t, c.disk), c.file, c.data); err == nil {
			t.Errorf("%s: no error", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	if _, err := flash(disk(t, 20<<20), "a.img", bytes.NewReader(img[:chunk]), int64(len(img)), func(string, int64, int64) {}); err == nil || !strings.Contains(err.Error(), "unvoll") {
		t.Errorf("cut transfer: %v", err)
	}
}
