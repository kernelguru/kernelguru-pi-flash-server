package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"
)

// Boot is what the server needs to know about the bootloader.
type Boot struct {
	ID      string `json:"id"`
	Pi5     bool   `json:"pi5"`
	Built   int64  `json:"built"`
	Signed  bool   `json:"signed"`
	Config  string `json:"config"`
	Problem string `json:"problem"`
}

const (
	mailbox  = 0xC0086400 // _IOWR(100, 0, char *)
	setOrder = 0x0003808b
	getOrder = 0x0003008b
	gencmd   = 0x00030080
	answered = 1 << 31
	// Bootloaders before January 2025 don't know a boot order for one start.
	orderSince = 1736726400
)

// property asks the Pi's firmware. A variable, so that the tests can answer instead.
var property = func(tag uint32, value []uint32) ([]uint32, error) {
	f, err := os.OpenFile("/dev/vcio", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	n := uint32(len(value) * 4)
	b := append([]uint32{n + 24, 0, tag, n, n}, value...)
	b = append(b, 0)
	if err := ioctl(f, mailbox, uintptr(unsafe.Pointer(&b[0]))); err != nil {
		return nil, err
	}
	if b[4]&answered == 0 {
		return nil, errors.New("nicht unterstützt")
	}
	return b[5 : len(b)-1], nil
}

func number(path string) int64 {
	b, _ := os.ReadFile(path)
	if len(b) != 4 {
		return 0
	}
	return int64(binary.BigEndian.Uint32(b))
}

func bootloader(tree string) Boot {
	compatible, _ := os.ReadFile(tree + "/compatible")
	b := Boot{ID: trim("/proc/sys/kernel/random/boot_id"), Pi5: bytes.Contains(compatible, []byte("bcm2712")),
		Built: number(tree + "/chosen/bootloader/build-timestamp"), Signed: number(tree+"/chosen/bootloader/signed") != 0}
	// one word for the result, then the command, which the answer replaces
	raw := make([]byte, 4+4096)
	copy(raw[4:], "bootloader_config")
	words := make([]uint32, len(raw)/4)
	for i := range words {
		words[i] = binary.LittleEndian.Uint32(raw[4*i:])
	}
	words, err := property(gencmd, words)
	if err != nil || words[0] != 0 {
		b.Problem = fmt.Sprintf("Die Bootloader-Einstellungen des Pi sind nicht lesbar (%v)", err)
		return b
	}
	for i, w := range words {
		binary.LittleEndian.PutUint32(raw[4*i:], w)
	}
	text, _, _ := bytes.Cut(raw[4:], []byte{0})
	b.Config = strings.ReplaceAll(string(text), "\r", "")
	return b
}

// bootNext sets the order for the next start only.
func bootNext(b Boot, order string) error {
	want, err := strconv.ParseUint(order, 0, 32)
	if err != nil || want == 0 {
		return errors.New("ungültige Startreihenfolge")
	}
	if b.Built != 0 && b.Built < orderSince {
		return errors.New("Der Bootloader des Pi ist zu alt dafür, nötig ist einer ab dem 14.01.2025")
	}
	if _, err := property(setOrder, []uint32{uint32(want)}); err != nil {
		return fmt.Errorf("Der Pi nimmt keine Startreihenfolge an (%v)", err)
	}
	if now, err := property(getOrder, []uint32{0}); err == nil && now[0] != uint32(want) {
		return errors.New("Der Pi hat die Startreihenfolge nicht übernommen")
	}
	return nil
}
