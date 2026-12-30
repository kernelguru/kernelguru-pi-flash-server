package main

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type Disk struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Model string `json:"model"`
	Size  int64  `json:"size"`
}

// Job is one image for one Pi, or a backup from it. There is at most one at a time, and only while it is open does the Pi get anything over TFTP.
type Job struct {
	Kind   string    `json:"kind"` // flash or backup
	Image  string    `json:"image"`
	Phase  string    `json:"phase"` // armed, booting, ready, starting, writing or reading, syncing, verifying, done, error, cancelled, expired
	Pi     string    `json:"pi"`
	Disks  []Disk    `json:"disks"`
	Target string    `json:"target"`
	Done   int64     `json:"done"`
	Total  int64     `json:"total"`
	Error  string    `json:"error"`
	Began  time.Time `json:"began"`
	path   string
	token  string
	fault  string // why the server refused a backup; the Pi may only see a broken connection
	seen   time.Time
}

type Jobs struct {
	mu  sync.Mutex
	job *Job
	now func() time.Time
}

const armedFor = 30 * time.Minute

var (
	errBusy   = errors.New("Es läuft gerade ein anderer Auftrag")
	errNoJob  = errors.New("Es gibt keinen offenen Auftrag")
	errTarget = errors.New("Dieses Laufwerk gibt es am Pi nicht (mehr) oder es hat sich geändert")
	sdPart    = regexp.MustCompile(`^[a-z0-9]+$`)
)

func (j *Job) open() bool {
	switch j.Phase {
	case "done", "cancelled", "expired":
		return false
	}
	return true
}

func (j *Job) busy() bool {
	switch j.Phase {
	case "starting", "writing", "reading", "syncing", "verifying":
		return true
	}
	return false
}

// current returns the open job or nil. Call with the lock held.
func (s *Jobs) current() *Job {
	if s.job != nil && s.job.open() && !s.job.busy() && s.now().Sub(s.job.seen) > armedFor {
		s.job.Phase = "expired"
	}
	if s.job == nil || !s.job.open() {
		return nil
	}
	return s.job
}

func (s *Jobs) snapshot() *Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current()
	if s.job == nil {
		return nil
	}
	c := *s.job
	c.Disks = append([]Disk{}, s.job.Disks...)
	return &c
}

func (s *Jobs) arm(kind, image, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.current(); j != nil && j.busy() && s.now().Sub(j.seen) < time.Minute {
		return errBusy
	}
	s.job = &Job{Kind: kind, Image: image, path: path, Phase: "armed", token: rand.Text() + rand.Text(), seen: s.now(), Began: s.now()}
	return nil
}

func (s *Jobs) cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.current(); j != nil {
		j.Phase = "cancelled"
	}
}

// boot is called for every TFTP request. The first Pi that asks gets the job, and nobody else its token.
func (s *Jobs) boot(client string, wantsToken bool) (token string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.current()
	if j == nil || j.Pi != "" && j.Pi != client {
		return "", false
	}
	if j.busy() && s.now().Sub(j.seen) < 20*time.Second {
		return "", false
	}
	if wantsToken {
		j.Pi, j.Phase, j.Disks, j.Error, j.seen = client, "booting", nil, "", s.now()
	}
	return j.token, true
}

// agent finds the job for a token. Call with the lock held.
func (s *Jobs) agent(token string) *Job {
	if j := s.current(); j != nil && subtle.ConstantTimeCompare([]byte(token), []byte(j.token)) == 1 {
		j.seen = s.now()
		return j
	}
	return nil
}

func (s *Jobs) poll(token string, disks []Disk) (cmd map[string]string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil {
		return nil, false
	}
	j.Disks = disks
	switch j.Phase {
	case "starting":
		return map[string]string{"cmd": j.Kind, "target": j.Target, "image": j.Image}, true
	case "error":
	default:
		j.Phase = "ready"
	}
	return map[string]string{"cmd": "wait"}, true
}

// start gets the name of the new file for a backup.
func (s *Jobs) start(want Disk, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.current()
	if j == nil || j.Phase != "ready" && j.Phase != "error" {
		return errNoJob
	}
	if s.now().Sub(j.seen) > 15*time.Second {
		return errors.New("Der Pi antwortet gerade nicht")
	}
	for _, d := range j.Disks {
		if d == want && sdPart.MatchString(d.Name) { // name, model and size as the user saw and confirmed them
			j.Target, j.Phase, j.Error, j.fault, j.Done, j.Total, j.Began = d.Name, "starting", "", "", 0, 0, s.now()
			if j.Kind == "backup" {
				j.Image = name
			}
			return nil
		}
	}
	return errTarget
}

func (s *Jobs) status(token, phase string, done, total int64, text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil {
		return false
	}
	if phase == "error" && j.fault != "" {
		text = j.fault
	}
	if phase == "done" && j.Kind == "backup" { // only the server knows that, see finish
		return true
	}
	switch phase {
	case "writing", "reading", "syncing", "verifying", "done", "error":
		j.Phase, j.Done, j.Total, j.Error = phase, done, total, text
	}
	return true
}

func (s *Jobs) image(token string) (*os.File, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil || j.Kind != "flash" || j.Phase != "starting" {
		return nil, "", errNoJob
	}
	f, err := os.Open(j.path)
	return f, j.Image, err
}

// backup returns the file name if the Pi with this token may send one now.
func (s *Jobs) backup(token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil || j.Kind != "backup" || j.Phase != "starting" {
		return "", false
	}
	j.Phase = "reading"
	return j.Image, true
}

func (s *Jobs) alive(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent(token) != nil
}

// finish ends a backup. store runs only if nobody has cancelled the job.
func (s *Jobs) finish(token string, store func() (string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil {
		return errNoJob
	}
	name, err := store()
	if err == nil {
		j.Phase, j.Image, j.Error = "done", name, ""
	}
	return err
}

func (s *Jobs) blame(token, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.agent(token); j != nil {
		j.fault = text
	}
}

func cmdline(url, token string) string {
	return strings.Join([]string{"console=ttyAMA10,115200", "console=tty1", "quiet", "loglevel=3", "panic=20",
		"flash.url=" + url, "flash.token=" + token}, " ") + "\n"
}
