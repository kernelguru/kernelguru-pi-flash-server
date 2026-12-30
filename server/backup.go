package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var errBroken = errors.New("Der Pi hat die Übertragung abgebrochen")

func free(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// guard passes a backup on until the job is cancelled or the server's disk is nearly full.
type guard struct {
	io.Writer
	check func() error
	left  int
}

func (g *guard) Write(p []byte) (int, error) {
	if g.left -= len(p); g.left <= 0 {
		if err := g.check(); err != nil {
			return 0, err
		}
		g.left = 32 << 20
	}
	return g.Writer.Write(p)
}

// receive stores a backup from the Pi. It only shows up in the list once it is complete and its checksum is right.
func (s *server) receive(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get("X-Flash-Token")
	name, ok := s.jobs.backup(token)
	if !ok {
		refuse(w, 410, "beendet")
		return
	}
	log.Printf("empfange %s von %s", name, r.RemoteAddr)
	name, err := s.store(token, name, r)
	if err != nil {
		log.Printf("Backup fehlgeschlagen: %v", err)
		if !errors.Is(err, errBroken) { // the Pi knows better why it stopped
			s.jobs.blame(token, err.Error())
		}
		refuse(w, 500, err.Error())
		return
	}
	log.Printf("Backup fertig: %s", name)
	answer(w, 200, map[string]bool{"ok": true})
}

func (s *server) store(token, name string, r *http.Request) (string, error) {
	f, err := os.CreateTemp(s.images, ".upload-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hash := sha256.New()
	out := &guard{Writer: io.MultiWriter(f, hash), check: func() error {
		if !s.jobs.alive(token) {
			return errNoJob
		}
		if n := free(s.images); n < s.minFree {
			return fmt.Errorf("Auf dem Server ist zu wenig Platz (noch %.1f GB frei)", float64(n)/1e9)
		}
		return nil
	}}
	n, err := io.Copy(out, r.Body)
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "", errBroken
	case err != nil:
		return "", err
	case n == 0:
		return "", errors.New("Der Pi hat nichts geschickt")
	case r.Trailer.Get("X-Flash-Sha256") != hex.EncodeToString(hash.Sum(nil)):
		return "", errors.New("Die Prüfsumme stimmt nicht")
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	err = s.jobs.finish(token, func() (string, error) {
		stem := strings.TrimSuffix(name, ".img.gz")
		for i := 2; ; i++ { // an upload may have taken the name in the meantime
			if _, err := os.Stat(filepath.Join(s.images, name)); err != nil {
				break
			}
			name = fmt.Sprintf("%s (%d).img.gz", stem, i)
		}
		return name, os.Rename(f.Name(), filepath.Join(s.images, name))
	})
	return name, err
}
