// The whole user space of the small Linux that the Pi boots from the network: PID 1, network, and the flashing.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Disk struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Model string `json:"model"`
	Size  int64  `json:"size"`
	Start bool   `json:"start"` // the Pi could start from it
}

type command struct {
	Cmd    string `json:"cmd"` // wait, flash, backup, boot, rescue or reboot
	Target string `json:"target"`
	Image  string `json:"image"`
	Order  string `json:"order"` // for the next start: with boot at once, with flash afterwards
	// for the rescue system
	Password string `json:"password"`
	Now      string `json:"now"`
}

type agent struct {
	url, token string
	http       *http.Client
	last       time.Time
	phase      string
	boot       Boot
	known      map[Disk]bool
	off        bool // switch off instead of a restart
}

func (a *agent) hello(found []Disk) map[string]any {
	return map[string]any{"disks": found, "boot": a.boot}
}

var errGone = errors.New("der Auftrag ist beendet")

func say(format string, args ...any) { fmt.Printf("[flash] "+format+"\r\n", args...) }

func trim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// look adds to each disk whether it can be started. It reads a disk only once, when it shows up.
func (a *agent) look(list []Disk, sys, dev string) []Disk {
	now := map[Disk]bool{}
	for i, d := range list {
		start, seen := a.known[d]
		if !seen {
			start = startable(sys, dev, d.Name)
		}
		now[d], list[i].Start = start, start
	}
	a.known = now
	return list
}

func disks(sys string) []Disk {
	list := []Disk{}
	dirs, _ := filepath.Glob(sys + "/*")
	for _, d := range dirs {
		name := filepath.Base(d)
		kind := ""
		switch {
		case strings.Contains(name, "boot") || strings.Contains(name, "rpmb"):
			continue
		case strings.HasPrefix(name, "nvme"):
			kind = "NVMe"
		case strings.HasPrefix(name, "mmcblk"):
			kind = "SD-Karte"
		case strings.HasPrefix(name, "sd"):
			kind = "USB"
		case strings.HasPrefix(name, "vd"): // emulator
			kind = "Virtuell"
		default:
			continue
		}
		sectors, _ := strconv.ParseInt(trim(d+"/size"), 10, 64)
		if sectors == 0 || trim(d+"/ro") == "1" {
			continue
		}
		model := trim(d + "/device/model")
		if model == "" {
			model = trim(d + "/device/name")
		}
		if v := trim(d + "/device/vendor"); kind == "USB" && v != "" {
			model = v + " " + model
		}
		list = append(list, Disk{Name: name, Kind: kind, Model: model, Size: sectors * 512})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list
}

func (a *agent) post(path string, body any, answer any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", a.url+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("X-Flash-Token", a.token)
	quick := *a.http
	quick.Timeout = 10 * time.Second
	res, err := quick.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusGone {
		return errGone
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("Server antwortet mit %s", res.Status)
	}
	if answer == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(answer)
}

type status struct {
	Phase string `json:"phase"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Error string `json:"error,omitempty"` // or a remark if it is done
}

func (a *agent) report(phase string, done, total int64) {
	if phase == a.phase && time.Since(a.last) < time.Second {
		return
	}
	if phase != a.phase || time.Since(a.last) > 0 && total > 0 {
		say("%s %d%%", phase, 100*done/max(total, 1))
	}
	a.phase, a.last = phase, time.Now()
	_ = a.post("/agent/status", status{Phase: phase, Done: done, Total: total}, nil)
}

func (a *agent) flash(c command, dev string) error {
	req, err := http.NewRequest("GET", a.url+"/agent/image", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Flash-Token", a.token)
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("Server antwortet mit %s", res.Status)
	}
	say("schreibe %s auf %s", c.Image, c.Target)
	n, err := flash(filepath.Join(dev, c.Target), c.Image, res.Body, res.ContentLength, a.report)
	if err == nil {
		say("fertig, %d Bytes geschrieben und geprueft", n)
	}
	return err
}

// tell makes sure that the server hears the result, or it would offer the same job after the restart.
func (a *agent) tell(s status) {
	a.phase = ""
	for range 60 {
		if e := a.post("/agent/status", s, nil); e == nil || errors.Is(e, errGone) {
			return
		}
		time.Sleep(time.Second)
	}
}

// run talks to the server until there is nothing left to do.
func (a *agent) run(sys, dev string) {
	for failures := 0; ; time.Sleep(time.Second) {
		found := a.look(disks(sys), sys, dev)
		var c command
		err := a.post("/agent/poll", a.hello(found), &c)
		if errors.Is(err, errGone) {
			say("%v", err)
			return
		}
		if err != nil {
			if failures++; failures%10 == 1 {
				say("Server nicht erreichbar: %v", err)
			}
			if failures > 600 {
				return
			}
			continue
		}
		failures = 0
		switch c.Cmd {
		case "reboot":
			return
		case "rescue":
			if err := a.rescue(c); err != nil {
				say("FEHLER: %v", err)
				a.tell(status{Phase: "failed", Error: err.Error()})
			}
			return
		case "boot":
			s := status{Phase: "done"}
			if err := bootNext(a.boot, c.Order); err != nil {
				say("FEHLER: %v", err)
				s = status{Phase: "failed", Error: err.Error()}
			}
			a.tell(s)
			return
		case "flash", "backup":
			known := false
			for _, d := range found {
				known = known || d.Name == c.Target
			}
			err := fmt.Errorf("Laufwerk %s gibt es nicht", c.Target)
			if known && c.Cmd == "backup" {
				err = a.backup(c, dev)
			} else if known {
				err = a.flash(c, dev)
			}
			s := status{Phase: "done"}
			if err != nil {
				say("FEHLER: %v", err)
				s = status{Phase: "error", Error: err.Error()}
			} else if c.Order != "" {
				if e := bootNext(a.boot, c.Order); e != nil {
					s.Error = "Das Startlaufwerk ließ sich nicht setzen: " + e.Error()
				}
			}
			a.tell(s)
			if err == nil {
				return
			}
		}
	}
}

func mount(what, where, kind string) {
	_ = os.MkdirAll(where, 0o755)
	if err := syscall.Mount(what, where, kind, 0, ""); err != nil && err != syscall.EBUSY {
		say("mount %s: %v", where, err)
	}
}

func console() {
	f, err := os.OpenFile("/dev/console", os.O_RDWR, 0)
	if err != nil {
		return
	}
	for fd := 0; fd < 3; fd++ {
		_ = syscall.Dup3(int(f.Fd()), fd, 0)
	}
}

// loadModules is for the emulator test. The Pi's kernel has every driver built in.
func loadModules() {
	files, _ := filepath.Glob("/modules/*.ko")
	for range 6 { // dependencies load in whatever pass their needs are met
		for _, m := range files {
			_ = exec.Command("/bin/busybox", "insmod", m).Run()
		}
	}
}

func network() string {
	for ; ; time.Sleep(2 * time.Second) {
		list, _ := net.Interfaces()
		for _, i := range list {
			wired, _ := os.Stat("/sys/class/net/" + i.Name + "/device")
			if wired == nil || strings.HasPrefix(i.Name, "wl") {
				continue
			}
			_ = exec.Command("/bin/busybox", "ip", "link", "set", i.Name, "up").Run()
			if exec.Command("/bin/busybox", "udhcpc", "-i", i.Name, "-n", "-q", "-t", "8", "-T", "2", "-s", "/udhcpc.sh").Run() == nil {
				return i.Name
			}
		}
		say("warte auf Netzwerk (LAN-Kabel?)")
	}
}

func main() {
	pid1 := os.Getpid() == 1
	if !pid1 && len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "nur als init im Mini-Linux; zum Testen: agent URL TOKEN SYSDIR DEVDIR")
		os.Exit(2)
	}
	a := &agent{http: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}}}
	if !pid1 {
		a.url, a.token = os.Args[1], os.Args[2]
		xzcat = []string{"xz", "-dc"}
		a.boot = bootloader("/proc/device-tree")
		a.run(os.Args[3], os.Args[4])
		return
	}
	mount("devtmpfs", "/dev", "devtmpfs")
	console()
	mount("proc", "/proc", "proc")
	mount("sysfs", "/sys", "sysfs")
	defer func() {
		say("Neustart")
		syscall.Sync()
		time.Sleep(2 * time.Second)
		if a.off {
			_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
		}
		_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
		select {}
	}()
	defer func() {
		if r := recover(); r != nil {
			say("abgestuerzt: %v", r)
			time.Sleep(20 * time.Second)
		}
	}()
	for _, word := range strings.Fields(trim("/proc/cmdline")) {
		if v, ok := strings.CutPrefix(word, "flash.url="); ok {
			a.url = v
		} else if v, ok := strings.CutPrefix(word, "flash.token="); ok {
			a.token = v
		}
	}
	say("Pi-Flash-Server: Mini-Linux gestartet, Server %s", a.url)
	loadModules()
	a.boot = bootloader("/proc/device-tree")
	say("Netzwerk %s bereit. Weiter geht es im Browser: %s", network(), a.url)
	a.run("/sys/block", "/dev")
}
