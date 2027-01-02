// Pi-Flash-Server: boots a Raspberry Pi 5 over the network and writes an image to its SSD, SD card or USB drive, or saves one.
package main

import (
	"bufio"
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var page []byte

//go:embed pi-setup.sh
var piSetup string

var imageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._()+-]{0,150}\.img(\.gz|\.xz)?$`)

type server struct {
	jobs     Jobs
	boot     string   // files for TFTP
	images   string   // uploads
	extra    []string // read-only image folders
	password string   // salt$hash
	port     string
	minFree  int64 // a backup stops before the server's disk is fuller than this
	mu       sync.Mutex
	sessions map[string]time.Time
}

type entry struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	Time  time.Time `json:"time"`
	Fixed bool      `json:"fixed"` // from a folder this server doesn't manage
}

func hashPassword(salt, password string) string {
	key, err := pbkdf2.Key(sha256.New, password, []byte(salt), 600_000, 32)
	if err != nil {
		panic(err)
	}
	return salt + "$" + hex.EncodeToString(key)
}

func (s *server) list() []entry {
	all := []entry{}
	for i, dir := range append([]string{s.images}, s.extra...) {
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			st, err := f.Info()
			if err != nil || !st.Mode().IsRegular() || !imageName.MatchString(f.Name()) {
				continue
			}
			all = append(all, entry{fmt.Sprintf("%d/%s", i, f.Name()), f.Name(), st.Size(), st.ModTime(), i > 0})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Time.After(all[j].Time) })
	return all
}

func (s *server) find(id string) (entry, string, bool) {
	for _, e := range s.list() {
		if e.ID == id {
			var i int
			_, _ = fmt.Sscanf(id, "%d/", &i)
			return e, filepath.Join(append([]string{s.images}, s.extra...)[i], e.Name), true
		}
	}
	return entry{}, "", false
}

func (s *server) openBoot(name, client, local string) (io.Reader, int64, error) {
	if name == "pieeprom.sig" || name == "pieeprom.upd" {
		if b, ok := s.jobs.bootloader(client, name); ok {
			log.Printf("TFTP: %s holt den neuen Bootloader (%s)", client, name)
			return bytes.NewReader(b), int64(len(b)), nil
		}
	}
	token, ok := s.jobs.boot(client, name == "cmdline.txt")
	if !ok {
		reason := "es ist kein Auftrag offen, also startet er normal"
		if j := s.jobs.snapshot(); j != nil && j.open() {
			reason = "der offene Auftrag gehört einem anderen Pi (" + j.Pi + ") oder läuft gerade"
		}
		log.Printf("TFTP: %s fragt nach %s, abgelehnt: %s", client, name, reason)
		return nil, 0, os.ErrNotExist
	}
	if name == "cmdline.txt" {
		text := cmdline("http://"+net.JoinHostPort(local, s.port), token)
		return strings.NewReader(text), int64(len(text)), nil
	}
	f, size, err := bootFile(s.boot, name)
	if err != nil {
		log.Printf("TFTP: %s fragt nach %s, gibt es hier nicht (meist normal)", client, name)
	}
	return f, size, err
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, code int, text string) {
	answer(w, code, map[string]string{"error": text})
}

func body(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(v)
}

func (s *server) loggedIn(r *http.Request) bool {
	c, err := r.Cookie("flash")
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.sessions[c.Value]
	return ok && time.Now().Before(until)
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Password string }
	_ = body(r, &in)
	s.mu.Lock()
	defer s.mu.Unlock() // one attempt at a time, and a second for each wrong one
	salt, _, _ := strings.Cut(s.password, "$")
	if subtle.ConstantTimeCompare([]byte(hashPassword(salt, in.Password)), []byte(s.password)) != 1 {
		time.Sleep(time.Second)
		refuse(w, 401, "Falsches Passwort")
		return
	}
	for k, until := range s.sessions {
		if time.Now().After(until) {
			delete(s.sessions, k)
		}
	}
	id := rand.Text() + rand.Text()
	s.sessions[id] = time.Now().Add(7 * 24 * time.Hour)
	http.SetCookie(w, &http.Cookie{Name: "flash", Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 7 * 86400})
	answer(w, 200, map[string]bool{"ok": true})
}

func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !imageName.MatchString(name) {
		refuse(w, 400, "Der Name muss auf .img, .img.gz oder .img.xz enden und darf nur einfache Zeichen enthalten")
		return
	}
	target := filepath.Join(s.images, name)
	if _, err := os.Stat(target); err == nil {
		refuse(w, 409, "Ein Image mit diesem Namen gibt es schon")
		return
	}
	f, err := os.CreateTemp(s.images, ".upload-*")
	if err == nil {
		defer os.Remove(f.Name())
		defer f.Close()
		var n int64
		n, err = io.Copy(f, r.Body)
		if err == nil && r.ContentLength >= 0 && n != r.ContentLength {
			err = errors.New("abgebrochen")
		}
		if err == nil {
			err = f.Close()
		}
		if err == nil {
			err = os.Rename(f.Name(), target)
		}
	}
	if err != nil {
		refuse(w, 500, "Upload fehlgeschlagen: "+err.Error())
		return
	}
	answer(w, 200, map[string]bool{"ok": true})
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("GET /pi-setup.sh", func(w http.ResponseWriter, r *http.Request) {
		ip, _, _ := net.SplitHostPort(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, strings.ReplaceAll(piSetup, "@SERVER@", ip))
	})
	mux.HandleFunc("POST /api/login", s.login)

	// The browser. Changing requests need a header that other sites can't send.
	user := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.loggedIn(r) {
				refuse(w, 401, "Bitte anmelden")
			} else if r.Method != "GET" && r.Header.Get("X-Flash") != "1" {
				refuse(w, 403, "Header fehlt")
			} else {
				h(w, r)
			}
		})
	}
	user("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		j := s.jobs.snapshot()
		out := map[string]any{"images": s.list(), "free": free(s.images), "job": j, "now": time.Now(), "last": s.jobs.known()}
		if j != nil {
			silence := 25 * time.Second
			if j.Phase == "updating" { // two restarts
				silence = 4 * time.Minute
			}
			out["lost"] = j.Phase != "armed" && j.open() && time.Since(j.seen) > silence
			out["open"] = j.open()
		}
		answer(w, 200, out)
	})
	user("PUT /api/images/{name}", s.upload)
	user("DELETE /api/images/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if j := s.jobs.snapshot(); j != nil && j.open() && j.path == filepath.Join(s.images, name) {
			refuse(w, 409, "Dieses Image wird gerade benutzt")
		} else if !imageName.MatchString(name) || os.Remove(filepath.Join(s.images, name)) != nil {
			refuse(w, 404, "Löschen hat nicht geklappt")
		} else {
			answer(w, 200, map[string]bool{"ok": true})
		}
	})
	user("POST /api/arm", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID string }
		_ = body(r, &in)
		e, path, ok := s.find(in.ID)
		if !ok {
			refuse(w, 404, "Dieses Image gibt es nicht mehr")
		} else if err := s.jobs.arm("flash", e.Name, path); err != nil {
			refuse(w, 409, err.Error())
		} else {
			answer(w, 200, map[string]bool{"ok": true})
		}
	})
	user("POST /api/backup", func(w http.ResponseWriter, r *http.Request) {
		if err := s.jobs.arm("backup", "", ""); err != nil {
			refuse(w, 409, err.Error())
			return
		}
		answer(w, 200, map[string]bool{"ok": true})
	})
	user("POST /api/rescue", func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(filepath.Join(s.boot, "rescue.tar.gz")); err != nil {
			refuse(w, 500, "Auf dem Server fehlt das Rettungssystem")
		} else if err := s.jobs.arm("rescue", "", ""); err != nil {
			refuse(w, 409, err.Error())
		} else {
			answer(w, 200, map[string]bool{"ok": true})
		}
	})
	user("POST /api/read", func(w http.ResponseWriter, r *http.Request) {
		if err := s.jobs.arm("drive", "", ""); err != nil {
			refuse(w, 409, err.Error())
			return
		}
		answer(w, 200, map[string]bool{"ok": true})
	})
	user("POST /api/boot", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Drive  string
			Always bool
		}
		_ = body(r, &in)
		if drives[in.Drive] == "" {
			refuse(w, 400, "Dieses Laufwerk kenne ich nicht")
		} else if err := s.jobs.choose(in.Drive, in.Always); err != nil {
			refuse(w, 409, err.Error())
		} else {
			answer(w, 200, map[string]bool{"ok": true})
		}
	})
	user("POST /api/back", func(w http.ResponseWriter, r *http.Request) {
		s.jobs.back()
		answer(w, 200, map[string]bool{"ok": true})
	})
	user("POST /api/confirm", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Order string }
		_ = body(r, &in)
		if err := s.jobs.confirm(in.Order); err != nil {
			refuse(w, 409, err.Error())
			return
		}
		answer(w, 200, map[string]bool{"ok": true})
	})
	user("GET /api/download/{id...}", func(w http.ResponseWriter, r *http.Request) {
		e, path, ok := s.find(r.PathValue("id"))
		f, err := os.Open(path)
		if !ok || err != nil {
			refuse(w, 404, "Dieses Image gibt es nicht mehr")
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="`+e.Name+`"`)
		http.ServeContent(w, r, "", e.Time, f)
	})
	user("POST /api/start", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Disk
			File  string `json:"file"`
			After bool   `json:"after"` // start from it afterwards
		}
		_ = body(r, &in)
		if j := s.jobs.snapshot(); j != nil && j.Kind == "backup" {
			in.File = strings.TrimSuffix(strings.TrimSpace(in.File), ".img.gz") + ".img.gz"
			if !imageName.MatchString(in.File) {
				refuse(w, 400, "Der Name darf nur einfache Buchstaben, Ziffern, Leerzeichen und . _ - + ( ) enthalten")
				return
			}
			if _, err := os.Stat(filepath.Join(s.images, in.File)); err == nil {
				refuse(w, 409, "Ein Image mit diesem Namen gibt es schon")
				return
			}
		}
		if err := s.jobs.start(in.Disk, in.File, in.After); err != nil {
			refuse(w, 409, err.Error())
			return
		}
		answer(w, 200, map[string]bool{"ok": true})
	})
	user("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
		s.jobs.cancel()
		answer(w, 200, map[string]bool{"ok": true})
	})

	// The Pi, known by the job's token
	mux.HandleFunc("POST /agent/poll", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Disks []Disk
			Boot  Boot
		}
		_ = body(r, &in)
		if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			s.jobs.reached(r.Header.Get("X-Flash-Token"), ip)
		}
		cmd, ok := s.jobs.poll(r.Header.Get("X-Flash-Token"), in.Disks, in.Boot)
		if !ok {
			refuse(w, 410, "beendet")
			return
		}
		answer(w, 200, cmd)
	})
	mux.HandleFunc("POST /agent/status", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Phase, Error string
			Done, Total  int64
		}
		_ = body(r, &in)
		if !s.jobs.status(r.Header.Get("X-Flash-Token"), in.Phase, in.Done, in.Total, in.Error) {
			refuse(w, 410, "beendet")
			return
		}
		answer(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /agent/rescue", func(w http.ResponseWriter, r *http.Request) {
		if ip, _, _ := net.SplitHostPort(r.RemoteAddr); !s.jobs.reached(r.Header.Get("X-Flash-Token"), ip) {
			refuse(w, 410, "beendet")
			return
		}
		w.Header().Set("Content-Type", "application/gzip") // not to be unpacked on the way
		http.ServeFile(w, r, filepath.Join(s.boot, "rescue.tar.gz"))
	})
	mux.HandleFunc("POST /agent/backup", s.receive)
	mux.HandleFunc("GET /agent/image", func(w http.ResponseWriter, r *http.Request) {
		f, name, err := s.jobs.image(r.Header.Get("X-Flash-Token"))
		if err != nil {
			refuse(w, 410, "beendet")
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			refuse(w, 500, "nicht lesbar")
			return
		}
		log.Printf("sende %s an %s", name, r.RemoteAddr)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprint(st.Size()))
		_, _ = io.Copy(w, f)
	})
	return mux
}

func main() {
	data := flag.String("data", "/data", "Daten und hochgeladene Images")
	boot := flag.String("boot", "/boot", "Dateien für den Netzwerkstart")
	extra := flag.String("images", "/images", "weitere Ordner mit Images, nur lesend, durch : getrennt")
	port := flag.String("port", "8090", "Port der Weboberfläche")
	tftp := flag.String("tftp", ":69", "Adresse für TFTP")
	flag.Parse()
	log.SetFlags(log.Ltime)
	file := filepath.Join(*data, "password")
	if flag.Arg(0) == "password" { // reads it from standard input
		text, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		text = strings.TrimRight(text, "\r\n")
		if len(text) < 8 {
			log.Fatal("mindestens 8 Zeichen")
		}
		if err := os.WriteFile(file, []byte(hashPassword(rand.Text(), text)), 0o600); err != nil {
			log.Fatal(err)
		}
		return
	}
	hash, err := os.ReadFile(file)
	if err != nil || len(hash) == 0 {
		log.Fatal("Kein Passwort gesetzt, bitte setup.sh benutzen")
	}
	s := &server{jobs: Jobs{now: time.Now}, boot: *boot, images: filepath.Join(*data, "images"), password: string(hash),
		port: *port, minFree: 1 << 30, sessions: map[string]time.Time{}}
	for _, d := range strings.Split(*extra, ":") {
		if d != "" {
			s.extra = append(s.extra, d)
		}
	}
	if err := os.MkdirAll(s.images, 0o700); err != nil {
		log.Fatal(err)
	}
	old, _ := filepath.Glob(filepath.Join(s.images, ".upload-*"))
	for _, f := range old {
		_ = os.Remove(f)
	}
	known := filepath.Join(*data, "last-boot.json")
	if b, err := os.ReadFile(known); err == nil {
		_ = json.Unmarshal(b, &s.jobs.last)
	}
	s.jobs.keep = func(i *Info) {
		b, _ := json.Marshal(i)
		if err := os.WriteFile(known, b, 0o600); err != nil {
			log.Printf("nicht gespeichert: %v", err)
		}
	}
	if s.jobs.eeprom, err = os.ReadFile(filepath.Join(*boot, "eeprom", "pieeprom.bin")); err != nil {
		log.Printf("ohne Bootloader-Image: %v", err)
	}
	udp, err := net.ListenPacket("udp4", *tftp)
	if err != nil {
		log.Fatalf("TFTP: %v", err)
	}
	go func() { log.Fatal(tftpServe(udp, s.openBoot)) }()
	log.Printf("Weboberfläche auf Port %s, TFTP auf %s", *port, *tftp)
	log.Fatal((&http.Server{Addr: ":" + *port, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}
