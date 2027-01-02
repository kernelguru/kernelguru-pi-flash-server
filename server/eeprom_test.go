package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeEEPROM has the same kinds of sections as a real image.
func fakeEEPROM() []byte {
	b := bytes.Repeat([]byte{0xff}, eepromSize)
	at := 0
	section := func(magic uint32, name string, body []byte) {
		binary.BigEndian.PutUint32(b[at:], magic)
		if name != "" {
			body = append(append([]byte(name), make([]byte, 16-len(name))...), body...)
		}
		binary.BigEndian.PutUint32(b[at+4:], uint32(len(body)))
		copy(b[at+8:], body)
		at = (at + 8 + len(body) + 7) &^ 7
	}
	pad := func(to int) { section(padMagic, "", bytes.Repeat([]byte{0xff}, to-at-8)) }
	section(0x55aaf00f, "", []byte("bootcode BUILD_TIMESTAMP=1796195647"))
	pad(partStart)
	section(fileMagic, "bootsys", []byte("sys"))
	pad(170 * erase)
	section(fileMagic, "bootconf.txt", []byte("[all]\nBOOT_ORDER=0xf461\n"))
	pad(partEnd)
	pad(eepromSize - erase)
	return b
}

const usual = "[all]\nBOOT_UART=1\n\n[all]\n\n[all]\nBOOT_ORDER=0xf4612\nTFTP_IP=192.168.1.125\nCLIENT_IP=192.168.1.106\n"

func TestConfig(t *testing.T) {
	for drive, want := range map[string][2]string{"sd": {"0xf461", "0xf4612"}, "nvme": {"0xf416", "0xf4162"}, "usb": {"0xf614", "0xf6142"}} {
		if a, b := orderOf(drive, false), orderOf(drive, true); a != want[0] || b != want[1] {
			t.Error(drive, a, b)
		}
	}
	c := reorder(usual, "0xf4162")
	if orderIn(c) != "0xf4162" || strings.Count(c, "BOOT_ORDER") != 1 || !strings.Contains(c, "BOOT_UART=1\n") ||
		!strings.Contains(c, "TFTP_IP=192.168.1.125\nCLIENT_IP=192.168.1.106\n") {
		t.Error(c)
	}
	if again := reorder(reorder(c, "0xf6142"), "0xf4162"); again != c {
		t.Errorf("grows: %q", again)
	}
	image := fakeEEPROM()
	good := Boot{Pi5: true, Built: 1750000000, Config: usual}
	if err := updatable(good, image); err != nil {
		t.Error(err)
	}
	for name, change := range map[string]func(*Boot){
		"pi 4":        func(b *Boot) { b.Pi5 = false },
		"signed":      func(b *Boot) { b.Signed = true },
		"signed 2":    func(b *Boot) { b.Config += "SIGNED_BOOT=1\n" },
		"frozen":      func(b *Boot) { b.Config += "FREEZE_VERSION=1\n" },
		"no update":   func(b *Boot) { b.Config += "ENABLE_SELF_UPDATE=0\n" },
		"empty":       func(b *Boot) { b.Config = "" },
		"unprintable": func(b *Boot) { b.Config += "\x01" },
		"maybe cut":   func(b *Boot) { b.Config += strings.Repeat("#", 1000) },
		"newer":       func(b *Boot) { b.Built = 1796195648 },
		"unknown":     func(b *Boot) { b.Built = 0 },
		"unreadable":  func(b *Boot) { b.Problem = "x" },
	} {
		b := good
		change(&b)
		if updatable(b, image) == nil {
			t.Error(name, "accepted")
		}
	}
	for name, bad := range map[string][]byte{"short": image[:1000], "empty": bytes.Repeat([]byte{0xff}, eepromSize)} {
		if _, err := withConfig(bad, c); err == nil {
			t.Error(name)
		}
	}
	if _, err := withConfig(image, strings.Repeat("x", 4077)); err == nil {
		t.Error("too long")
	}
}

// With PIEEPROM and RPI_EEPROM (their repository), compare with Raspberry Pi's own tools.
func TestOfficial(t *testing.T) {
	original, err := os.ReadFile(os.Getenv("PIEEPROM"))
	if err != nil {
		t.Skip("PIEEPROM not set")
	}
	tools, dir := os.Getenv("RPI_EEPROM"), t.TempDir()
	for _, config := range []string{reorder(usual, "0xf4162"), "A=1", strings.Repeat("#123456", 582), "[all]\nBOOT_ORDER=0xf461\n"} {
		os.WriteFile(filepath.Join(dir, "conf"), []byte(config), 0o600)
		out, sig := filepath.Join(dir, "out"), filepath.Join(dir, "sig")
		if b, err := exec.Command("python3", filepath.Join(tools, "rpi-eeprom-config"), "-c", filepath.Join(dir, "conf"), "-o", out, os.Getenv("PIEEPROM")).CombinedOutput(); err != nil {
			t.Fatal(err, string(b))
		}
		want, _ := os.ReadFile(out)
		got, err := withConfig(original, config)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("differs for %.40q: %v", config, err)
		}
		now := time.Unix(1800000000, 0)
		cmd := exec.Command(filepath.Join(tools, "rpi-eeprom-digest"), "-c", "2712", "-i", out, "-o", sig)
		cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH=1800000000")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(b))
		}
		if want, _ := os.ReadFile(sig); !bytes.Equal(want, signature(got, now)) {
			t.Errorf("signature differs: %s", want)
		}
	}
	if builtAt(original) == 0 {
		t.Error("no version")
	}
}

func TestOrderJob(t *testing.T) {
	now := time.Now()
	s := &Jobs{now: func() time.Time { return now }, eeprom: fakeEEPROM()}
	pi := Boot{ID: "a", Pi5: true, Built: 1750000000, Config: usual}
	token := ""
	start := func(id string) {
		t.Helper()
		pi.ID = id
		var ok bool
		if token, ok = s.boot("10.0.0.5", true); !ok {
			t.Fatal("no network start")
		}
	}
	poll := func(want string) {
		t.Helper()
		if c, ok := s.poll(token, nil, pi); !ok || c["cmd"] != want {
			t.Fatal(c, ok, "expected", want, s.job.Error)
		}
	}
	files := func(client string) bool {
		_, a := s.bootloader(client, "pieeprom.sig")
		b, c := s.bootloader(client, "pieeprom.upd")
		if a && c {
			at := 170 * erase // what the bootloader would do
			pi.Config = string(b[at+24:][:binary.BigEndian.Uint32(b[at+4:])-16])
		}
		return a && c
	}
	kept := 0
	s.keep = func(*Info) { kept++ }
	choose := func(drive string, always, ok bool) {
		t.Helper()
		if err := s.choose(drive, always); (err == nil) != ok {
			t.Fatal(drive, always, err)
		}
	}
	s.arm("drive", "", "")
	choose("nvme", false, false) // the Pi isn't there yet
	start("a")
	poll("wait")
	choose("nvme", true, true)
	poll("wait")
	if files("10.0.0.5") {
		t.Fatal("bootloader without confirmation")
	}
	s.back()
	if s.confirm("0xf4162") == nil {
		t.Fatal("confirmed after going back")
	}
	poll("wait")
	choose("sd", true, false) // is already so
	choose("nvme", true, true)
	if s.confirm("0xf6142") == nil {
		t.Fatal("confirmed something else")
	}
	if err := s.confirm("0xf4162"); err != nil {
		t.Fatal(err)
	}
	s.back() // too late
	poll("reboot")
	poll("reboot") // still the same start
	if s.arm("drive", "", "") == nil {
		t.Fatal("new job during the update")
	}
	if files("10.0.0.6") {
		t.Fatal("bootloader for another Pi")
	}
	if !files("10.0.0.5") {
		t.Fatal("no bootloader")
	}
	now = now.Add(time.Minute)
	start("b")
	poll("reboot")
	if j := s.snapshot(); j.Phase != "done" || j.Order != "0xf4162" || files("10.0.0.5") {
		t.Fatalf("%+v", j)
	}
	if l := s.known(); l.Order != "0xf4162" || kept != 2 {
		t.Fatalf("%+v %d", l, kept)
	}

	// the Pi doesn't take it, and may not try for ever
	s.arm("drive", "", "")
	start("d")
	poll("wait")
	choose("usb", true, true)
	s.confirm("0xf6142")
	poll("reboot")
	old, n := pi.Config, 0
	for ; files("10.0.0.5"); n++ {
		if n > 20 {
			t.Fatal("endless")
		}
	}
	pi.Config = old
	start("e")
	poll("reboot")
	if j := s.snapshot(); j.Phase != "failed" || j.Error == "" {
		t.Fatalf("%+v", j)
	}
	// not for good, but for one start, unless it is too old
	s.arm("drive", "", "")
	pi.Signed = true
	start("f")
	poll("wait")
	choose("nvme", true, false)
	pi.Built = onceSince - 1
	poll("wait")
	choose("usb", false, false)
	pi.Built = onceSince
	poll("wait")
	choose("usb", false, true)
	if c, _ := s.poll(token, nil, pi); c["cmd"] != "boot" || c["order"] != "0xf614" {
		t.Fatal(c)
	}
	s.status(token, "done", 0, 0, "")
	if _, ok := s.boot("10.0.0.5", true); ok {
		t.Fatal("network start after the job")
	}
	// after flashing
	s.arm("flash", "a.img", "a.img")
	start("h")
	d := Disk{"nvme0n1", "NVMe", "x", 1, true}
	s.poll(token, []Disk{d}, pi)
	if s.confirm("") == nil {
		t.Fatal("bootloader change in a flash job")
	}
	if err := s.start(d, "", true); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.poll(token, []Disk{d}, pi); c["cmd"] != "flash" || c["order"] != "0xf416" {
		t.Fatal(c)
	}
	s.status(token, "writing", 1, 2, "")
	if l := s.known(); !l.Stale || l.First != "nvme0n1" {
		t.Fatalf("%+v", l)
	}
}

func TestFirst(t *testing.T) {
	sd, nvme, usb := Disk{"mmcblk0", "SD-Karte", "", 1, true}, Disk{"nvme0n1", "NVMe", "", 1, true}, Disk{"sda", "USB", "", 1, true}
	empty := Disk{"mmcblk0", "SD-Karte", "", 1, false}
	for _, c := range []struct {
		order string
		disks []Disk
		known bool
		name  string
	}{
		{"0xf4612", []Disk{sd, nvme, usb}, true, "mmcblk0"},
		{"0xf4612", []Disk{empty, nvme, usb}, true, "nvme0n1"},
		{"0xf6142", []Disk{sd, nvme, usb}, true, "sda"},
		{"0xf4612", []Disk{empty}, true, ""},
		{"0xf4612", nil, true, ""},
		{"0xf41", []Disk{nvme}, true, ""},
		{"0xf71", []Disk{nvme}, false, ""},
		{"0xf461", []Disk{{"sda", "USB", "", 1, false}, {"sdb", "USB", "", 1, true}}, true, "sdb"},
		{"", []Disk{sd}, false, ""},
	} {
		if known, name := first(c.order, c.disks); known != c.known || name != c.name {
			t.Error(c, known, name)
		}
	}
}

func TestRescueJob(t *testing.T) {
	now := time.Now()
	s := &Jobs{now: func() time.Time { return now }, keep: func(*Info) {}}
	s.arm("rescue", "", "")
	first := s.snapshot().Secret
	if len(first) != 14 {
		t.Fatal(first)
	}
	token, _ := s.boot("10.0.0.5", true)
	for range 2 { // the answer may get lost
		if c, _ := s.poll(token, nil, Boot{ID: "a"}); c["cmd"] != "rescue" || c["password"] != first || c["now"] == "" {
			t.Fatal(c)
		}
	}
	s.status(token, "loading", 1, 2, "")
	s.reached(token, "10.0.0.7")
	s.status(token, "running", 0, 0, "SHA256:x")
	if c, ok := s.poll(token, nil, Boot{ID: "a"}); !ok || c["cmd"] != "wait" {
		t.Fatal(c)
	}
	if j := s.snapshot(); j.Phase != "running" || j.Note != "SHA256:x" || j.Addr != "10.0.0.7" || j.Secret != first {
		t.Fatalf("%+v", j)
	}
	if s.arm("drive", "", "") == nil {
		t.Fatal("another job while it runs")
	}
	s.cancel()
	if j := s.snapshot(); j.Phase != "stopping" {
		t.Fatalf("%+v", j)
	}
	if c, _ := s.poll(token, nil, Boot{ID: "a"}); c["cmd"] != "reboot" {
		t.Fatal(c)
	}
	if j := s.snapshot(); j.Phase != "done" || j.Secret != "" {
		t.Fatalf("%+v", j)
	}
	if _, ok := s.boot("10.0.0.5", true); ok {
		t.Fatal("starts again")
	}
	// one that is gone doesn't block
	s.arm("rescue", "", "")
	token, _ = s.boot("10.0.0.5", true)
	s.status(token, "running", 0, 0, "")
	if s.snapshot().Secret == first {
		t.Fatal("same password")
	}
	now = now.Add(2 * time.Minute)
	s.cancel()
	if j := s.snapshot(); j.Phase != "cancelled" {
		t.Fatalf("%+v", j)
	}
}
