package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fetch(t *testing.T, addr, name string, options ...string) ([]byte, string) {
	t.Helper()
	to, _ := net.ResolveUDPAddr("udp", addr)
	c, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer c.Close()
	req := append([]byte{0, 1}, name+"\x00octet\x00"...)
	for _, o := range options {
		req = append(append(req, o...), 0)
	}
	c.WriteTo(req, to)
	var data []byte
	block := 512
	buf := make([]byte, 2000)
	for {
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			t.Fatal(err)
		}
		switch buf[1] {
		case 5:
			return nil, "error"
		case 6:
			for i, f := 0, strings.Split(string(buf[2:n]), "\x00"); i+1 < len(f); i += 2 {
				if f[i] == "blksize" {
					fmt.Sscan(f[i+1], &block)
				}
			}
			c.WriteTo([]byte{0, 4, 0, 0}, from)
		case 3:
			data = append(data, buf[4:n]...)
			c.WriteTo([]byte{0, 4, buf[2], buf[3]}, from)
			if n-4 < block {
				return data, fmt.Sprint(binary.BigEndian.Uint16(buf[2:]))
			}
		}
	}
}

func TestAll(t *testing.T) {
	dir, extra := t.TempDir(), t.TempDir()
	boot := filepath.Join(dir, "boot")
	os.MkdirAll(filepath.Join(boot, "overlays"), 0o755)
	kernel := bytes.Repeat([]byte("kernel!"), 20000)
	os.WriteFile(filepath.Join(boot, "kernel_2712.img"), kernel, 0o644)
	os.WriteFile(filepath.Join(boot, "exact"), kernel[:1024*3], 0o644)
	os.WriteFile(filepath.Join(dir, "secret"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(extra, "malum.img.gz"), []byte("macos"), 0o600)
	os.WriteFile(filepath.Join(extra, "malum.img.part"), []byte("no"), 0o600)
	s := &server{jobs: Jobs{now: time.Now}, boot: boot, images: filepath.Join(dir, "images"), extra: []string{extra},
		password: hashPassword("salt", "geheim123"), port: "8090", sessions: map[string]time.Time{}}
	os.Mkdir(s.images, 0o700)
	udp, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer udp.Close()
	go tftpServe(udp, s.openBoot)
	tftp := udp.LocalAddr().String()
	web := httptest.NewServer(s.handler())
	defer web.Close()

	cookie := ""
	call := func(method, path string, in any, token string) (int, map[string]any) {
		t.Helper()
		var b io.Reader
		if raw, ok := in.([]byte); ok {
			b = bytes.NewReader(raw)
		} else {
			j, _ := json.Marshal(in)
			b = bytes.NewReader(j)
		}
		r, _ := http.NewRequest(method, web.URL+path, b)
		r.Header.Set("Cookie", cookie)
		if token != "" {
			r.Header.Set("X-Flash-Token", token)
		} else {
			r.Header.Set("X-Flash", "1")
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if c := res.Header.Get("Set-Cookie"); c != "" {
			cookie, _, _ = strings.Cut(c, ";")
		}
		out := map[string]any{}
		data, _ := io.ReadAll(res.Body)
		json.Unmarshal(data, &out)
		out["raw"] = string(data)
		return res.StatusCode, out
	}
	want := func(what string, got, code int) {
		t.Helper()
		if got != code {
			t.Fatalf("%s: %d, expected %d", what, got, code)
		}
	}
	for _, p := range []string{"GET /api/state", "POST /api/arm", "POST /api/start", "PUT /api/images/a.img", "DELETE /api/images/a.img"} {
		m, u, _ := strings.Cut(p, " ")
		c, _ := call(m, u, nil, "")
		want(p+" without login", c, 401)
	}
	c, _ := call("POST", "/api/login", map[string]string{"Password": "falsch"}, "")
	want("wrong password", c, 401)
	c, _ = call("POST", "/api/login", map[string]string{"Password": "geheim123"}, "")
	want("login", c, 200)
	r, _ := http.NewRequest("POST", web.URL+"/api/cancel", nil)
	r.Header.Set("Cookie", cookie)
	res, _ := http.DefaultClient.Do(r)
	want("no header", res.StatusCode, 403)

	c, _ = call("PUT", "/api/images/pi os.img", []byte("0123456789"), "")
	want("upload", c, 200)
	c, _ = call("PUT", "/api/images/pi os.img", []byte("x"), "")
	want("upload again", c, 409)
	c, _ = call("PUT", "/api/images/..%2Fevil.img", []byte("x"), "")
	want("upload outside", c, 400)
	_, st := call("GET", "/api/state", nil, "")
	if len(st["images"].([]any)) != 2 {
		t.Fatal(st["raw"])
	}

	if _, e := fetch(t, tftp, "kernel_2712.img"); e != "error" {
		t.Fatal("TFTP without a job")
	}
	c, _ = call("POST", "/api/arm", map[string]string{"ID": "1/../secret"}, "")
	want("arm unknown", c, 404)
	c, _ = call("POST", "/api/arm", map[string]string{"ID": "1/malum.img.gz"}, "")
	want("arm", c, 200)
	for _, o := range [][]string{nil, {"tsize", "0", "blksize", "1024"}, {"blksize", "9000"}} {
		if d, _ := fetch(t, tftp, "1a2b3c4d/kernel_2712.img", o...); !bytes.Equal(d, kernel) {
			t.Fatal("kernel differs", o, len(d))
		}
	}
	if d, _ := fetch(t, tftp, "exact", "blksize", "1024"); len(d) != 3072 {
		t.Fatal("whole blocks", len(d))
	}
	for _, n := range []string{"../secret", "1a2b3c4d/../../secret", "overlays", "missing"} {
		if _, e := fetch(t, tftp, n); e != "error" {
			t.Fatal("got", n)
		}
	}
	line, _ := fetch(t, tftp, "1a2b3c4d/cmdline.txt")
	if !strings.Contains(string(line), "flash.url=http://127.0.0.1:8090 ") {
		t.Fatal(string(line))
	}
	_, token, _ := strings.Cut(strings.TrimSpace(string(line)), "flash.token=")
	if _, ok := s.jobs.boot("10.0.0.9", true); ok {
		t.Fatal("a second Pi got the job")
	}
	disk := Disk{"nvme0n1", "NVMe", "Test", 256e9}
	c, _ = call("POST", "/agent/poll", []Disk{disk}, "wrong")
	want("wrong token", c, 410)
	_, a := call("POST", "/agent/poll", []Disk{disk}, token)
	if a["cmd"] != "wait" {
		t.Fatal(a)
	}
	c, _ = call("GET", "/agent/image", nil, token)
	want("image before confirmation", c, 410)
	c, _ = call("POST", "/api/start", Disk{"nvme0n1", "NVMe", "Other", 256e9}, "")
	want("other disk", c, 409)
	c, _ = call("POST", "/api/start", disk, "")
	want("start", c, 200)
	_, a = call("POST", "/agent/poll", []Disk{disk}, token)
	if a["cmd"] != "flash" || a["target"] != "nvme0n1" {
		t.Fatal(a)
	}
	_, a = call("GET", "/agent/image", nil, token)
	if a["raw"] != "macos" {
		t.Fatal(a)
	}
	call("POST", "/agent/status", map[string]any{"phase": "writing", "done": 5, "total": 10}, token)
	c, _ = call("POST", "/api/arm", map[string]string{"ID": "0/pi os.img"}, "")
	want("arm while writing", c, 409)
	call("POST", "/agent/status", map[string]any{"phase": "done"}, token)
	if _, e := fetch(t, tftp, "cmdline.txt"); e != "error" {
		t.Fatal("still boots from here after it is done")
	}
	c, _ = call("POST", "/agent/poll", []Disk{disk}, token)
	want("poll after done", c, 410)

	call("POST", "/api/arm", map[string]string{"ID": "0/pi os.img"}, "")
	c, _ = call("DELETE", "/api/images/pi%20os.img", nil, "")
	want("delete in use", c, 409)
	s.jobs.now = func() time.Time { return time.Now().Add(31 * time.Minute) }
	if _, e := fetch(t, tftp, "cmdline.txt"); e != "error" {
		t.Fatal("expired job")
	}
	c, _ = call("DELETE", "/api/images/pi%20os.img", nil, "")
	want("delete", c, 200)
	c, _ = call("DELETE", "/api/images/malum.img.gz", nil, "")
	want("delete foreign", c, 404)
	_, a = call("GET", "/pi-setup.sh", nil, "")
	if !strings.Contains(a["raw"].(string), `server="127.0.0.1"`) {
		t.Fatal("setup script")
	}
}
