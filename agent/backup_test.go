package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const mib = 1 << 20

// parted makes a sparse disk of the given size with data in it, and partitions it with the given command.
func parted(t *testing.T, size int64, stdin string, cmd ...string) string {
	t.Helper()
	if _, err := exec.LookPath(cmd[0]); err != nil {
		t.Skip(cmd[0], "missing")
	}
	p := filepath.Join(t.TempDir(), "disk")
	f, _ := os.Create(p)
	f.Truncate(size)
	junk := make([]byte, 9*mib)
	rand.Read(junk)
	f.WriteAt(junk, 5*mib)
	f.Close()
	c := exec.Command(cmd[0], append(cmd[1:], p)...)
	c.Stdin = strings.NewReader(stdin)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return p
}

func TestBackup(t *testing.T) {
	gpt := []string{"sgdisk", "-n1:2048:+10M", "-n2:0:+20M", "-c2:zwei"}
	for name, c := range map[string]struct {
		disk string
		want int64
		same bool // image is the unchanged start of the disk
	}{
		"gpt, much free space":   {parted(t, 150*mib, "", gpt...), 32 * mib, false},
		"gpt, little free space": {parted(t, 60*mib, "", gpt...), 60 * mib, true},
		"mbr":                    {parted(t, 150*mib, "2048,20480,c\n,40960,83\n", "sfdisk", "-q", "-X", "dos"), 31 * mib, true},
		"mbr, logical":           {parted(t, 150*mib, "1 : start=2048,size=20480,type=c\n2 : start=22528,size=81920,type=5\n5 : start=24576,size=30720,type=83\n", "sfdisk", "-q", "-X", "dos"), 51 * mib, true},
		"no table":               {parted(t, 40*mib, "", "true"), 40 * mib, true},
	} {
		f, _ := os.Open(c.disk)
		st, _ := f.Stat()
		before, _ := os.ReadFile(c.disk)
		end, patches := extent(f, st.Size(), 512)
		if end != c.want || (len(patches) == 0) != c.same {
			t.Errorf("%s: %d MiB, %d patches", name, end/mib, len(patches))
			continue
		}
		var out bytes.Buffer
		var done atomic.Int64
		if err := save(f, end, patches, &out, &done); err != nil || done.Load() != end {
			t.Fatal(name, err, done.Load())
		}
		// back to a smaller disk, with the same program that flashes
		to := disk(t, int(end)+3*mib)
		if n, err := run(to, "a.img.gz", out.Bytes()); err != nil || n != end {
			t.Fatal(name, n, err)
		}
		cmd := exec.Command("gzip", "-dc")
		cmd.Stdin = bytes.NewReader(out.Bytes())
		image, err := cmd.Output()
		if err != nil || int64(len(image)) != end {
			t.Fatal(name, err)
		}
		if c.same && !bytes.Equal(image, before[:end]) {
			t.Error(name, "differs")
		}
		if !c.same && !bytes.Equal(image[34*512:31*mib], before[34*512:31*mib]) {
			t.Error(name, "partitions differ")
		}
		if strings.HasPrefix(name, "gpt") {
			p := filepath.Join(t.TempDir(), "image")
			os.WriteFile(p, image, 0o600)
			text, err := exec.Command("sgdisk", "-v", p).CombinedOutput()
			if err != nil || !strings.Contains(string(text), "No problems found") {
				t.Errorf("%s: %s", name, text)
			}
			if text, _ = exec.Command("sgdisk", "-p", p).CombinedOutput(); !strings.Contains(string(text), "zwei") {
				t.Errorf("%s: %s", name, text)
			}
		}
		after, _ := os.ReadFile(c.disk)
		if !bytes.Equal(before, after) {
			t.Error(name, "backup changed the disk")
		}
	}
}

// A damaged table must never lead to less than the whole disk.
func TestExtentDamaged(t *testing.T) {
	p := parted(t, 150*mib, "", "sgdisk", "-n1:2048:+10M")
	good, _ := os.ReadFile(p)
	for _, at := range []int{510, 512, 512 + 16, 512 + 32, 512 + 80, 1024 + 40, 1024 + 128*100} {
		bad := bytes.Clone(good[:len(good)])
		bad[at] ^= 0x41
		if end, patches := extent(bytes.NewReader(bad), int64(len(bad)), 512); end != int64(len(bad)) || patches != nil {
			t.Errorf("byte %d: %d", at, end)
		}
	}
}

type badDisk struct{}

func (badDisk) ReadAt(p []byte, off int64) (int, error) {
	if off >= 3*chunk {
		return 0, errors.New("medium error")
	}
	return len(p), nil
}

func TestBackupReadError(t *testing.T) {
	var done atomic.Int64
	if err := save(badDisk{}, 100*chunk, nil, &bytes.Buffer{}, &done); !errors.Is(err, errRead) {
		t.Fatal(err)
	}
}
