package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestStartable(t *testing.T) {
	for _, tool := range []string{"mkfs.vfat", "mcopy"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool, "missing")
		}
	}
	dir := t.TempDir()
	for bits, size := range map[string]int64{"12": 4 * mib, "16": 64 * mib, "32": 300 * mib} {
		p := filepath.Join(dir, "fat"+bits)
		f, _ := os.Create(p)
		f.Truncate(size)
		f.Close()
		must := func(name string, args ...string) {
			t.Helper()
			if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v %s", name, err, out)
			}
		}
		check := func(what string, want bool) {
			t.Helper()
			f, _ := os.Open(p)
			defer f.Close()
			if startFiles(f) != want {
				t.Errorf("FAT%s, %s: not %v", bits, what, want)
			}
		}
		must("mkfs.vfat", "-F", bits, "-n", "CONFIG", p)
		check("empty", false)
		// enough long names that config.txt ends up in a later cluster of the folder
		small := filepath.Join(dir, "x")
		os.WriteFile(small, []byte("x"), 0o600)
		args := []string{"-i", p}
		for i := range 90 {
			n := filepath.Join(dir, fmt.Sprintf("ein ziemlich langer Dateiname %d.dtb", i))
			os.WriteFile(n, nil, 0o600)
			args = append(args, n)
		}
		must("mcopy", append(args, "::")...)
		check("other files", false)
		must("mcopy", "-i", p, small, "::config.txt")
		check("config.txt", true)
		must("mdel", "-i", p, "::config.txt")
		check("deleted", false)
		must("mmd", "-i", p, "::config.txt")
		check("folder", false)
		must("mcopy", "-i", p, small, "::autoboot.txt")
		check("autoboot.txt", true)
	}
	f, _ := os.Create(filepath.Join(dir, "junk"))
	defer f.Close()
	junk := make([]byte, 4096)
	for i := range junk {
		junk[i] = 0xAA
	}
	junk[510], junk[511] = 0x55, 0xAA
	f.Write(junk)
	if startFiles(f) {
		t.Error("junk")
	}

	// with partitions, as the kernel shows them
	sys, dev := t.TempDir(), t.TempDir()
	os.MkdirAll(sys+"/nvme0n1/nvme0n1p2", 0o755)
	os.WriteFile(sys+"/nvme0n1/nvme0n1p2/partition", []byte("2"), 0o600)
	os.WriteFile(dev+"/nvme0n1", junk, 0o600)
	if startable(sys, dev, "nvme0n1") {
		t.Error("nothing there")
	}
	os.Symlink(filepath.Join(dir, "fat32"), dev+"/nvme0n1p2")
	if !startable(sys, dev, "nvme0n1") {
		t.Error("partition not found")
	}
}
