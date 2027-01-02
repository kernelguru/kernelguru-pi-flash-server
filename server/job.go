package main

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Disk struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Model string `json:"model"`
	Size  int64  `json:"size"`
	Start bool   `json:"start"` // the Pi could start from it
}

// Job is one image for one Pi, a backup from it, or a change of its boot order. There is at most one at a time, and only while it is open does the Pi get anything over TFTP.
type Job struct {
	Kind   string    `json:"kind"` // flash, backup, rescue, or drive, which becomes boot (order for the next start) or order (for good)
	Image  string    `json:"image"`
	Phase  string    `json:"phase"` // armed, booting, ready, starting, writing or reading, syncing, verifying, done, error, updating, loading, running, stopping, failed, cancelled, expired
	Pi     string    `json:"pi"`
	Disks  []Disk    `json:"disks"`
	Target string    `json:"target"`
	Done   int64     `json:"done"`
	Total  int64     `json:"total"`
	Error  string    `json:"error"`
	Note   string    `json:"note"`
	Drive  string    `json:"drive"` // the one to start from
	Order  string    `json:"order"`
	Addr   string    `json:"addr"`   // the small Linux can have another address than the bootloader
	Secret string    `json:"secret"` // password for the rescue system
	Old    string    `json:"old"`    // boot order until now
	Config string    `json:"config"` // the bootloader's settings with the new order
	Began  time.Time `json:"began"`
	path   string
	token  string
	boot   Boot
	update []byte // bootloader image and its signature, only while the Pi is to fetch them
	sig    []byte
	sent   int
	fault  string // why the server refused a backup; the Pi may only see a broken connection
	seen   time.Time
}

type Jobs struct {
	mu  sync.Mutex
	job *Job
	now func() time.Time
	// the bootloader image that new settings go into
	eeprom []byte
	// what a Pi said last about how it starts, and where to keep it
	last *Info
	keep func(*Info)
}

const (
	armedFor = 30 * time.Minute
	maxSent  = 8 // requests for one bootloader update; some ask twice, for the size and for the file
)

var (
	errBusy   = errors.New("Es läuft gerade ein anderer Auftrag")
	errNoJob  = errors.New("Es gibt keinen offenen Auftrag")
	errTarget = errors.New("Dieses Laufwerk gibt es am Pi nicht (mehr) oder es hat sich geändert")
	sdPart    = regexp.MustCompile(`^[a-z0-9]+$`)
)

func (j *Job) open() bool {
	switch j.Phase {
	case "done", "failed", "cancelled", "expired":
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
	c.update, c.sig = nil, nil
	if !c.open() {
		c.Secret = ""
	}
	c.Disks = append([]Disk{}, s.job.Disks...)
	return &c
}

func (s *Jobs) arm(kind, image, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.current(); j != nil && j.busy() && s.now().Sub(j.seen) < time.Minute {
		return errBusy
	}
	if j := s.current(); j != nil && (j.Phase == "updating" && s.now().Sub(j.seen) < 5*time.Minute ||
		j.Kind == "rescue" && (j.Phase == "loading" || j.Phase == "running" || j.Phase == "stopping") && s.now().Sub(j.seen) < time.Minute) {
		return errBusy
	}
	s.job = &Job{Kind: kind, Image: image, path: path, Phase: "armed", token: rand.Text() + rand.Text(), seen: s.now(), Began: s.now()}
	if kind == "rescue" {
		s.job.Secret = password()
	}
	return nil
}

func (s *Jobs) cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.current(); j != nil {
		if j.Kind == "rescue" && j.Phase == "running" && s.now().Sub(j.seen) < time.Minute {
			j.Phase = "stopping" // the Pi has to hear it, as it goes on without this server otherwise
			return
		}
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
		j.Pi, j.seen = client, s.now()
		if j.Phase != "updating" {
			j.Phase, j.Disks, j.Error = "booting", nil, ""
		}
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

func (s *Jobs) poll(token string, disks []Disk, boot Boot) (cmd map[string]string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil {
		return nil, false
	}
	j.Disks = disks
	if j.Kind == "rescue" && (j.Phase == "running" || j.Phase == "stopping") {
		if j.Phase == "stopping" {
			j.Phase = "done"
			return map[string]string{"cmd": "reboot"}, true
		}
		return map[string]string{"cmd": "wait"}, true
	}
	s.learn(j, disks, boot)
	switch j.Kind {
	case "rescue":
		j.Phase = "loading"
		return map[string]string{"cmd": "rescue", "password": j.Secret, "now": strconv.FormatInt(s.now().Unix(), 10)}, true
	case "boot":
		return map[string]string{"cmd": "boot", "order": j.Order}, true
	case "order":
		return map[string]string{"cmd": s.verify(j, boot)}, true
	case "drive":
		j.boot, j.Old = boot, orderIn(boot.Config)
	}
	switch j.Phase {
	case "starting":
		return map[string]string{"cmd": j.Kind, "target": j.Target, "image": j.Image, "order": j.Order}, true
	case "error":
	default:
		j.Phase = "ready"
	}
	return map[string]string{"cmd": "wait"}, true
}

func (s *Jobs) known() *Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	c := *s.last
	return &c
}

// learn remembers how the Pi starts.
func (s *Jobs) learn(j *Job, disks []Disk, boot Boot) {
	if l := s.last; l != nil && l.ID == boot.ID && slices.Equal(l.Disks, disks) {
		return
	}
	s.last = &Info{ID: boot.ID, Time: s.now(), Pi: j.Pi, Built: boot.Built, Order: orderIn(boot.Config), Problem: boot.Problem, Disks: disks}
	s.last.Known, s.last.First = first(s.last.Order, disks)
	s.keep(s.last)
}

// verify says what the Pi has to do while its boot order changes for good.
func (s *Jobs) verify(j *Job, boot Boot) string {
	if j.Phase != "updating" {
		return "wait"
	}
	if boot.ID == j.boot.ID { // it didn't hear that it should restart
		return "reboot"
	}
	j.update, j.sig = nil, nil
	if orderIn(boot.Config) == j.Order {
		j.Phase = "done"
	} else {
		j.Phase, j.Error = "failed", "Der Pi hat den neuen Bootloader nicht übernommen. Es gilt weiter die alte Reihenfolge."
		if j.sent == 0 {
			j.Error += " Er hat die Datei nicht abgeholt."
		}
	}
	return "reboot"
}

// choose picks the drive to start from, after the Pi has said how it starts now. For good needs another confirmation.
func (s *Jobs) choose(drive string, always bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.current()
	if j == nil || j.Kind != "drive" || j.Phase != "ready" {
		return errNoJob
	}
	if s.now().Sub(j.seen) > 15*time.Second {
		return errors.New("Der Pi antwortet gerade nicht")
	}
	if !always {
		if j.boot.Built != 0 && j.boot.Built < onceSince {
			return errors.New("Der Bootloader des Pi ist zu alt für einen einmaligen Start, nötig ist einer ab dem 14.01.2025")
		}
		j.Kind, j.Phase, j.Drive, j.Order = "boot", "starting", drive, orderOf(drive, false)
		return nil
	}
	if s.eeprom == nil {
		return errors.New("Auf dem Server fehlt das Bootloader-Image")
	}
	if err := updatable(j.boot, s.eeprom); err != nil {
		return err
	}
	order := orderOf(drive, true)
	if j.Old == order {
		return errors.New("Diese Reihenfolge ist schon eingestellt")
	}
	j.Kind, j.Drive, j.Order, j.Config = "order", drive, order, reorder(j.boot.Config, order)
	return nil
}

// back leaves the confirmation without a change.
func (s *Jobs) back() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.current(); j != nil && j.Kind == "order" && j.Phase == "ready" {
		j.Kind, j.Drive, j.Order, j.Config = "drive", "", "", ""
	}
}

// confirm prepares the new bootloader for the Pi's next start. order is what the user has seen.
func (s *Jobs) confirm(order string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.current()
	if j == nil || j.Kind != "order" || j.Phase != "ready" || j.Order != order {
		return errNoJob
	}
	if s.now().Sub(j.seen) > 15*time.Second {
		return errors.New("Der Pi antwortet gerade nicht")
	}
	image, err := withConfig(s.eeprom, j.Config)
	if err != nil {
		return err
	}
	j.update, j.sig, j.sent, j.Phase, j.Began = image, signature(image, s.now()), 0, "updating", s.now()
	return nil
}

// bootloader is asked for the update files at every network start, and has them only after the user's confirmation.
func (s *Jobs) bootloader(client, name string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.current()
	if j == nil || j.Phase != "updating" || j.Pi != client || j.update == nil {
		return nil, false
	}
	j.seen = s.now()
	if name == "pieeprom.sig" {
		return j.sig, j.sent < maxSent // a Pi that can't write its bootloader could otherwise try for ever
	}
	j.sent++
	return j.update, j.sent <= maxSent
}

// start gets the name of the new file for a backup.
func (s *Jobs) start(want Disk, name string, after bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.current()
	if j == nil || j.Kind != "flash" && j.Kind != "backup" || j.Phase != "ready" && j.Phase != "error" {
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
			j.Drive, j.Order = "", ""
			if drive := driveOf(d.Kind); after && drive != "" && j.Kind == "flash" {
				j.Drive, j.Order = drive, orderOf(drive, false)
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
	case "running":
		if j.Kind == "rescue" {
			j.Phase, j.Note, j.Began = phase, text, s.now()
		}
	case "done":
		j.Phase, j.Error, j.Note = phase, "", text
	case "writing", "reading", "syncing", "verifying", "loading", "error", "failed":
		j.Phase, j.Done, j.Total, j.Error = phase, done, total, text
		if phase == "writing" && s.last != nil && !s.last.Stale {
			s.last.Stale = true
			s.keep(s.last)
		}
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

// reached remembers where the Pi's small Linux calls from.
func (s *Jobs) reached(token, addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.agent(token)
	if j == nil {
		return false
	}
	j.Addr = addr
	return true
}

// password makes one that is easy to type: no characters that look alike, and no y and z.
func password() string {
	const letters = "abcdefghkmnpqrstuvwx23456789"
	b := make([]byte, 12)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			panic(err)
		}
		b[i] = letters[n.Int64()]
	}
	return string(b[:4]) + "-" + string(b[4:8]) + "-" + string(b[8:])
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
