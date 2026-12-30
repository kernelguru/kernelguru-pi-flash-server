package main

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoot(t *testing.T) {
	defer func(f func(uint32, []uint32) ([]uint32, error)) { property = f }(property)
	tree := t.TempDir()
	os.MkdirAll(tree+"/chosen/bootloader", 0o755)
	os.WriteFile(filepath.Join(tree, "compatible"), []byte("raspberrypi,5-model-b\x00brcm,bcm2712\x00"), 0o644)
	os.WriteFile(tree+"/chosen/bootloader/build-timestamp", binary.BigEndian.AppendUint32(nil, 1750000000), 0o644)
	config, order, broken := "[all]\nBOOT_ORDER=0xf4612\n", uint32(0), false
	property = func(tag uint32, v []uint32) ([]uint32, error) {
		switch tag {
		case gencmd:
			raw := make([]byte, 4*len(v))
			copy(raw[4:], config)
			out := make([]uint32, len(v))
			for i := range out {
				out[i] = binary.LittleEndian.Uint32(raw[4*i:])
			}
			return out, nil
		case setOrder:
			if !broken {
				order = v[0]
			}
			return v, nil
		case getOrder:
			return []uint32{order}, nil
		}
		return nil, errors.New("unknown")
	}
	b := bootloader(tree)
	if !b.Pi5 || b.Built != 1750000000 || b.Signed || b.Config != config || b.Problem != "" || b.ID == "" {
		t.Fatalf("%+v", b)
	}
	if err := bootNext(b, "0xf614"); err != nil || order != 0xf614 {
		t.Fatal(err, order)
	}
	broken = true
	if bootNext(b, "0xf461") == nil {
		t.Error("not noticed that the order is not set")
	}
	if err := bootNext(Boot{Built: orderSince - 1}, "0xf614"); err == nil || !strings.Contains(err.Error(), "zu alt") {
		t.Error(err)
	}
	if bootNext(b, "") == nil {
		t.Error("empty order")
	}
	property = func(uint32, []uint32) ([]uint32, error) { return nil, errors.New("no") }
	if b = bootloader(tree); b.Problem == "" {
		t.Error("unreadable settings not reported")
	}
}
