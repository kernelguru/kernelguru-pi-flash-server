package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Boot is what the small Linux says about the Pi's bootloader.
type Boot struct {
	ID      string `json:"id"` // changes with every start
	Pi5     bool   `json:"pi5"`
	Built   int64  `json:"built"`
	Signed  bool   `json:"signed"`
	Config  string `json:"config"`
	Problem string `json:"problem"`
}

// Info is how a Pi starts, as it was at the given time.
type Info struct {
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Pi      string    `json:"pi"`
	Built   int64     `json:"built"`
	Order   string    `json:"order"`
	Problem string    `json:"problem"`
	Disks   []Disk    `json:"disks"`
	Known   bool      `json:"known"` // whether First says something
	First   string    `json:"first"` // name of the disk it starts from normally, empty if there is none
	Stale   bool      `json:"stale"` // something was written since
}

// Bootloaders before January 2025 don't know a boot order for one start.
const onceSince = 1736726400

// first works out the disk that a boot order leads to. The network doesn't count, as this server offers nothing without a job.
func first(order string, disks []Disk) (known bool, name string) {
	digits := strings.TrimPrefix(order, "0x")
	for i := len(digits) - 1; i >= 0; i-- {
		switch c := digits[i : i+1]; c {
		case "1", "4", "6":
			for _, d := range disks {
				if d.Start && drives[driveOf(d.Kind)] == c {
					return true, d.Name
				}
			}
		case "2":
		case "f":
			return true, ""
		default: // HTTP, USB boot mode, stop
			return false, ""
		}
	}
	return digits != "", ""
}

// drives are the digits for BOOT_ORDER, which the bootloader reads from right to left.
var drives = map[string]string{"sd": "1", "nvme": "6", "usb": "4"}

// orderOf puts one drive first and the others after it, if network is set with the network before all of them.
func orderOf(drive string, network bool) string {
	order := drives[drive]
	for _, d := range []string{"1", "6", "4"} {
		if d != drives[drive] {
			order = d + order
		}
	}
	if network {
		order += "2"
	}
	return "0xf" + order
}

func driveOf(kind string) string {
	return map[string]string{"SD-Karte": "sd", "NVMe": "nvme", "USB": "usb"}[kind]
}

var orderLine = regexp.MustCompile(`(?m)^[ \t]*BOOT_ORDER[ \t]*=[ \t]*(\S+).*$\n?`)

func orderIn(config string) string {
	if all := orderLine.FindAllStringSubmatch(config, -1); all != nil {
		return strings.ToLower(all[len(all)-1][1])
	}
	return ""
}

// reorder changes nothing but BOOT_ORDER.
func reorder(config, order string) string {
	config = strings.TrimSpace(orderLine.ReplaceAllString(config, ""))
	for strings.HasSuffix(config, "\n[all]") { // left over from earlier changes
		config = strings.TrimSpace(strings.TrimSuffix(config, "[all]"))
	}
	return config + "\n\n[all]\nBOOT_ORDER=" + order + "\n"
}

var buildTime = regexp.MustCompile(`BUILD_TIMESTAMP=(\d+)`)

func builtAt(image []byte) int64 {
	m := buildTime.FindSubmatch(image)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseInt(string(m[1]), 10, 64)
	return n
}

// updatable says why this Pi's bootloader must not be written, if so.
func updatable(b Boot, image []byte) error {
	have := builtAt(image)
	setting := func(name string) string {
		all := regexp.MustCompile(`(?m)^[ \t]*`+name+`[ \t]*=[ \t]*(\S+)`).FindAllStringSubmatch(b.Config, -1)
		if all == nil {
			return ""
		}
		return all[len(all)-1][1]
	}
	switch {
	case b.Problem != "":
		return errors.New(b.Problem)
	case !b.Pi5:
		return errors.New("Das geht nur mit einem Raspberry Pi 5, 500 oder CM5")
	case b.Signed || setting("SIGNED_BOOT") != "" && setting("SIGNED_BOOT") != "0":
		return errors.New("Dieser Pi startet nur signierte Software, seinen Bootloader ändere ich nicht")
	case setting("ENABLE_SELF_UPDATE") == "0" || setting("FREEZE_VERSION") == "1":
		return errors.New("In den Bootloader-Einstellungen des Pi sind Updates abgeschaltet (ENABLE_SELF_UPDATE oder FREEZE_VERSION)")
	case !strings.Contains(b.Config, "=") || len(b.Config) > 1000 || strings.ContainsFunc(b.Config, func(r rune) bool {
		return r != '\n' && r != '\r' && r != '\t' && (r < ' ' || r > '~')
	}):
		return errors.New("Die Bootloader-Einstellungen des Pi ließen sich nicht sicher lesen, deshalb ändere ich nichts")
	case have == 0 || b.Built == 0:
		return errors.New("Die Version des Bootloaders ist unbekannt")
	case b.Built > have:
		return fmt.Errorf("Der Bootloader des Pi (%s) ist neuer als der dieses Servers (%s). Bitte zuerst den Server aktualisieren",
			day(b.Built), day(have))
	}
	return nil
}

func day(unix int64) string { return time.Unix(unix, 0).UTC().Format("02.01.2006") }

const (
	fileMagic  = 0x55aaf11f
	padMagic   = 0x55aafeef
	eepromSize = 2 << 20
	erase      = 4096
	partStart  = 64 << 10
	partEnd    = partStart + 988<<10
)

// withConfig puts new settings into Raspberry Pi's bootloader image, byte for byte like their rpi-eeprom-config does.
func withConfig(original []byte, config string) ([]byte, error) {
	if len(original) != eepromSize {
		return nil, errors.New("das Bootloader-Image hat die falsche Größe")
	}
	if len(config) > erase-20 {
		return nil, errors.New("die Bootloader-Einstellungen sind zu lang")
	}
	image, be := bytes.Clone(original), binary.BigEndian
	at, next := -1, partEnd
	for off := 0; off+24 < len(image); {
		magic, length := be.Uint32(image[off:]), int(be.Uint32(image[off+4:]))
		if magic == 0 || magic == 0xffffffff {
			break
		}
		if magic&0xfffff00f != 0x55aaf00f || length > len(image)-off-8 {
			return nil, errors.New("das Bootloader-Image ist beschädigt")
		}
		if at >= 0 && magic != padMagic {
			next = min(off, partEnd)
			break
		}
		if magic == fileMagic && off >= partStart && off < partEnd && string(bytes.TrimRight(image[off+8:off+20], "\x00")) == "bootconf.txt" {
			at = off
		}
		off = (off + 8 + length + 7) &^ 7
	}
	if at < 0 || at%erase != 0 || at+erase > next {
		return nil, errors.New("im Bootloader-Image fehlt der Platz für die Einstellungen")
	}
	be.PutUint32(image[at+4:], uint32(len(config)+16))
	end := at + 24 + copy(image[at+24:], config)
	for ; end%8 != 0; end++ {
		image[end] = 0xff
	}
	if next-end >= 8 {
		be.PutUint32(image[end:], padMagic)
		be.PutUint32(image[end+4:], uint32(next-end-8))
		for i := end + 8; i < next; i++ {
			image[i] = 0xff
		}
	}
	return image, nil
}

// signature is the file that has the bootloader check the image before it writes, and only once.
func signature(image []byte, now time.Time) []byte {
	return fmt.Appendf(nil, "%x\nts: %d\ntarget-soc: 2712\n", sha256.Sum256(image), now.Unix())
}
