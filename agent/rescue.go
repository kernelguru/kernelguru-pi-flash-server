package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const rescueRoot = "/rescue"

// rescue unpacks a complete Linux into memory and runs it until the user ends it in the browser or types reboot.
func (a *agent) rescue(c command) error {
	// The Pi has no clock that survives without power or a battery, and certificates need the time.
	if now, _ := strconv.ParseInt(c.Now, 10, 64); now > time.Now().Unix() {
		_ = syscall.Settimeofday(&syscall.Timeval{Sec: now})
	}
	mount("tmpfs", rescueRoot, "tmpfs")
	if err := a.unpack(); err != nil {
		return err
	}
	bind := func(from, to string) error {
		_ = os.MkdirAll(to, 0o755)
		return syscall.Mount(from, to, "", syscall.MS_BIND|syscall.MS_REC, "")
	}
	mount("devpts", "/dev/pts", "devpts")
	mount("tmpfs", "/dev/shm", "tmpfs")
	for _, d := range []string{"/dev", "/proc", "/sys"} {
		if err := bind(d, rescueRoot+d); err != nil {
			return fmt.Errorf("%s: %w", d, err)
		}
	}
	if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		_ = os.WriteFile(rescueRoot+"/etc/resolv.conf", b, 0o644)
	}

	// Programs like busybox's reboot ask process 1 with signals.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGUSR1, syscall.SIGUSR2)
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_CAD_OFF)

	cmd := exec.Command("/etc/rescue/start")
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: rescueRoot, Setsid: true}
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "TERM=linux", "LANG=C.UTF-8"}
	cmd.Stdin = strings.NewReader(c.Password + "\n")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	print := ""
	for range 300 {
		if print = trim(rescueRoot + "/run/fingerprint"); print != "" {
			break
		}
		select {
		case err := <-ended:
			return fmt.Errorf("das Rettungssystem ist nicht gestartet: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
	if print == "" {
		return errors.New("das Rettungssystem ist nicht rechtzeitig gestartet")
	}
	a.tell(status{Phase: "running", Error: print})
	say("Rettungssystem laeuft")

	// From here on only the user ends it: not an unreachable server, nor one that was restarted and has forgotten the job.
	for {
		select {
		case s := <-signals:
			a.off = s == syscall.SIGUSR1 || s == syscall.SIGUSR2
			for range 5 {
				if e := a.post("/agent/status", status{Phase: "done"}, nil); e == nil || errors.Is(e, errGone) {
					break
				}
				time.Sleep(time.Second)
			}
			quit()
			return nil
		case err := <-ended:
			say("SSH ist beendet: %v", err)
			ended = nil
		case <-time.After(time.Second):
			var next command
			if a.post("/agent/poll", a.hello(nil), &next) == nil && next.Cmd == "reboot" {
				quit()
				return nil
			}
		}
	}
}

func (a *agent) unpack() error {
	req, err := http.NewRequest("GET", a.url+"/agent/rescue", nil)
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
	say("lade das Rettungssystem")
	net := &counter{r: res.Body}
	cmd := exec.Command("/bin/busybox", "tar", "-xz", "-C", rescueRoot)
	cmd.Stdin = io.TeeReader(net, writer(func(int) { a.report("loading", net.n.Load(), res.ContentLength) }))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("das Rettungssystem ließ sich nicht entpacken: %v %.200s", err, out)
	}
	if net.n.Load() != res.ContentLength {
		return errors.New("die Übertragung ist unvollständig")
	}
	return nil
}

type writer func(int)

func (w writer) Write(p []byte) (int, error) { w(len(p)); return len(p), nil }

// quit ends all programs and unmounts what the user had mounted, so that nothing is lost.
func quit() {
	say("Rettungssystem wird beendet")
	_ = os.Chdir("/")
	running := func() bool {
		all, _ := filepath.Glob("/proc/[0-9]*/cmdline") // empty for the kernel's own and for ended ones
		for _, p := range all {
			if p != "/proc/1/cmdline" && trim(p) != "" {
				return true
			}
		}
		return false
	}
	wait := func() {
		for i := 0; i < 50 && running(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	_ = syscall.Kill(-1, syscall.SIGHUP)
	_ = syscall.Kill(-1, syscall.SIGTERM)
	_ = syscall.Kill(-1, syscall.SIGCONT)
	wait()
	syscall.Sync()
	unmount() // FUSE file systems such as NTFS need their program for that
	_ = syscall.Kill(-1, syscall.SIGKILL)
	wait()
	unmount()
}

func unmount() {
	b, _ := os.ReadFile("/proc/mounts")
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		f := strings.Fields(lines[i])
		if len(f) < 4 || !strings.HasPrefix(f[1], rescueRoot+"/") {
			continue
		}
		where := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(f[1])
		top := strings.TrimPrefix(where, rescueRoot)
		if top == "/dev" || top == "/proc" || top == "/sys" || strings.HasPrefix(top, "/dev/") || strings.HasPrefix(top, "/sys/") {
			continue
		}
		if err := syscall.Unmount(where, 0); err != nil {
			say("%s nicht ausgehaengt: %v", where, err)
		}
	}
}
