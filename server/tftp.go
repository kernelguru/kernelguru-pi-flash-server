package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The Pi asks for SERIAL/file first and for plain file if that isn't there.
var serialDir = regexp.MustCompile(`^[0-9a-fA-F]{8}/`)

// tftpServe answers read requests. open decides what a client gets; an error there sends the Pi on to its next boot device.
func tftpServe(conn net.PacketConn, open func(name, client, local string) (io.Reader, int64, error)) error {
	buf := make([]byte, 2048)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			continue
		}
		go tftpSend(bytes.Clone(buf[:n]), from.(*net.UDPAddr), open)
	}
}

func tftpError(c net.Conn, code uint16, text string) {
	b := binary.BigEndian.AppendUint16([]byte{0, 5}, code)
	_, _ = c.Write(append(append(b, text...), 0))
}

func tftpSend(req []byte, from *net.UDPAddr, open func(name, client, local string) (io.Reader, int64, error)) {
	if len(req) < 4 || req[0] != 0 {
		return
	}
	c, err := net.DialUDP("udp", nil, from) // a port of its own per transfer, as TFTP wants it
	if err != nil {
		return
	}
	defer c.Close()
	if req[1] != 1 {
		tftpError(c, 2, "read only")
		return
	}
	words := strings.Split(string(req[2:]), "\x00")
	if len(words) < 2 {
		return
	}
	name := serialDir.ReplaceAllString(strings.TrimPrefix(path.Clean("/"+words[0]), "/"), "")
	local := c.LocalAddr().(*net.UDPAddr).IP.String()
	file, size, err := open(name, from.IP.String(), local)
	if err != nil {
		tftpError(c, 1, "file not found")
		return
	}
	if f, ok := file.(io.Closer); ok {
		defer f.Close()
	}
	block := 512
	var oack []byte
	for i := 2; i+1 < len(words); i += 2 {
		value := words[i+1]
		switch strings.ToLower(words[i]) {
		case "blksize":
			v, err := strconv.Atoi(value)
			if err != nil || v < 8 {
				continue
			}
			block = min(v, 1468) // fits one Ethernet frame
			value = strconv.Itoa(block)
		case "tsize":
			value = strconv.FormatInt(size, 10)
		default:
			continue
		}
		oack = append(append(append(append(oack, words[i]...), 0), value...), 0)
	}
	// send repeats a packet until its block is acknowledged
	answer := make([]byte, 600)
	send := func(packet []byte, want uint16) bool {
		for range 6 {
			if _, err := c.Write(packet); err != nil {
				return false
			}
			end := time.Now().Add(time.Second)
			for {
				_ = c.SetReadDeadline(end)
				n, err := c.Read(answer)
				if err != nil {
					var t net.Error
					if errors.As(err, &t) && t.Timeout() {
						break
					}
					return false
				}
				if n >= 4 && answer[1] == 5 {
					return false // clients also do this on purpose, after asking for the size
				}
				if n >= 4 && answer[1] == 4 && binary.BigEndian.Uint16(answer[2:]) == want {
					return true
				}
			}
		}
		return false
	}
	if oack != nil && !send(append([]byte{0, 6}, oack...), 0) {
		return
	}
	data := make([]byte, block+4)
	for n := uint16(1); ; n++ {
		got, err := io.ReadFull(file, data[4:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			tftpError(c, 0, "read error")
			return
		}
		data[1] = 3
		binary.BigEndian.PutUint16(data[2:], n)
		if !send(data[:4+got], n) {
			return
		}
		if got < block {
			log.Printf("TFTP: %s an %s", name, from.IP)
			return
		}
	}
}

// bootFile opens a file below dir; name is already cleaned.
func bootFile(dir, name string) (io.Reader, int64, error) {
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, 0, os.ErrNotExist
	}
	return f, st.Size(), nil
}
