package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/macmini/guard"
	"github.com/bbockelm/htc-fleet/macmini/network"
	"github.com/bbockelm/htc-fleet/macmini/owner"
)

// runGuard watches the machine's owner and the job. It runs as root, because
// it must be able to kill the job and delete its files whatever state
// HTCondor is in; in a pool without root it runs as the same user.
func runGuard(c *config) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// The wrapper is this program. A Mac where it is not protected takes no jobs.
	if err := checkWrapper(self); err != nil {
		return err
	}
	if ciSIPOff {
		fmt.Fprintln(os.Stderr, "htc-mac: a build for tests, which runs jobs without System Integrity Protection")
	}
	g := &keeper{c: c, self: self, limits: guard.Limits{MemoryBytes: uint64(c.MemoryMB) << 20, Leave: time.Duration(c.LeaveSeconds) * time.Second}}
	if c.JobUser != "" {
		u, err := user.Lookup(c.JobUser)
		if err != nil {
			return err
		}
		g.family.UID, _ = strconv.Atoi(u.Uid)
		if g.family.UID == 0 || os.Geteuid() != 0 {
			return errors.New("with SLOT1_USER the guard runs as root, and SLOT1_USER is not root")
		}
	}
	_ = os.Remove(c.GuardSocket)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: c.GuardSocket})
	if err != nil {
		return err
	}
	defer l.Close()
	if err := os.Chmod(c.GuardSocket, 0o666); err != nil { // who may ask is decided by account
		return err
	}
	go func() {
		for {
			conn, err := l.AcceptUnix()
			if err != nil {
				return
			}
			go g.answer(conn)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		g.look()
		select {
		case <-stop:
			g.mu.Lock()
			g.kill("the guard is stopping")
			return nil
		case <-tick.C:
		}
	}
}

type keeper struct {
	c      *config
	self   string // this program, which is also the job wrapper
	limits guard.Limits

	mu        sync.Mutex
	family    guard.Family
	members   []guard.Proc
	watcher   owner.Watcher
	ownerBack time.Time
	awake     *os.Process // holds off sleep while a job runs
}

// judge says whether the owner is away, and whether the machine has been
// unused for the wanted seconds, so that a job may start. An idle time of 0 is
// somebody being there, whatever is wanted.
func judge(idle, wanted int) (away, unused bool) {
	unused = idle > 0 && idle >= wanted
	return unused || idle >= 60, unused
}

// ready says whether a job may start: the Mac has been unused for long
// enough, enough disk is free, and the network is not metered.
func ready(unused bool, free, wanted int64, metered bool) bool {
	return unused && free >= wanted && !metered
}

func (g *keeper) look() {
	var seen owner.Presence
	metered := false
	if g.c.SimulateIdle != "" {
		text, _ := os.ReadFile(g.c.SimulateIdle)
		seen = owner.Simulate(string(text))
	} else {
		seen = g.watcher.Look()
		metered = network.Metered()
	}
	idle := seen.Idle(g.c.WhileLoggedIn)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	away, unused := judge(idle, g.c.IdleSeconds)
	if away {
		g.ownerBack = time.Time{}
	} else if g.ownerBack.IsZero() {
		g.ownerBack = now
	}
	g.refresh()
	if why := g.limits.Verdict(guard.Seen{Now: now, Members: g.members, OwnerBack: g.ownerBack, Critical: guard.Critical()}); why != "" {
		g.kill(why)
	}
	g.stayAwake(len(g.members) > 0)

	var memory uint64
	for _, p := range g.members {
		memory += p.Memory()
	}
	report := fmt.Sprintf("OwnerIdleSeconds = %d\nOwnerBack = %v\nOwnerLoggedIn = %v\nNetworkMetered = %v\nMacReady = %v\nJobMemoryMb = %d\nGuardTime = %d\n",
		idle, !g.ownerBack.IsZero(), seen.LoggedIn, metered, ready(unused, freeMB(g.c.Execute), g.c.FreeDiskMB, metered), memory>>20, now.Unix())
	if err := replace(g.c.OwnerFile, report); err != nil {
		log.Print(err)
	}
}

func (g *keeper) refresh() {
	g.members = g.family.Members(guard.Processes())
	guard.Measure(g.members)
}

// kill ends every process of the job. One pass can miss a process that is
// being started, so it goes on until none is left.
func (g *keeper) kill(why string) {
	killed := 0
	for range 100 {
		g.refresh()
		if len(g.members) == 0 {
			break
		}
		for _, pid := range guard.PIDs(g.members) {
			if syscall.Kill(pid, syscall.SIGKILL) == nil {
				killed++
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if killed > 0 {
		log.Printf("%s: sent %d kills, %d processes left", why, killed, len(g.members))
	}
}

func (g *keeper) stayAwake(busy bool) {
	if g.c.JobUser == "" {
		return // only where the machine is ours to keep awake
	}
	if busy && g.awake == nil {
		p, err := os.StartProcess("/usr/bin/caffeinate", []string{"caffeinate", "-i", "-w", strconv.Itoa(os.Getpid())}, &os.ProcAttr{})
		if err == nil {
			g.awake = p
		}
	} else if !busy && g.awake != nil {
		_ = g.awake.Kill()
		_, _ = g.awake.Wait()
		g.awake = nil
	}
}

// answer serves one request from the job's account:
//
//	clean  before a job: kill what is left of the last one and delete its files
//	start  the caller is about to become the job
func (g *keeper) answer(conn *net.UnixConn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	uid, pid, err := peer(conn)
	want := os.Getuid()
	if g.family.UID != 0 {
		want = g.family.UID
	}
	if err != nil || uid != want {
		return
	}
	request, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	verb, dir, _ := strings.Cut(strings.TrimSpace(request), " ")
	g.mu.Lock()
	defer g.mu.Unlock()
	switch verb {
	case "clean":
		err = g.clean(pid, dir)
	case "start":
		err = g.start(pid)
	default:
		err = errors.New("unknown request")
	}
	if err != nil {
		log.Printf("%s: %v", verb, err)
		fmt.Fprintln(conn, "no", strings.ReplaceAll(err.Error(), "\n", "; "))
		return
	}
	fmt.Fprintln(conn, "ok")
}

func (g *keeper) start(pid int) error {
	if !g.ownerBack.IsZero() {
		return errors.New("the owner is back")
	}
	for _, p := range guard.Processes() {
		if p.PID == pid {
			g.family.Adopt(p)
			return nil
		}
	}
	return errors.New("the caller is gone")
}

func (g *keeper) clean(caller int, dir string) error {
	if _, err := guard.TopOf(g.c.Execute, dir); err != nil {
		return err
	}
	// The program may have been replaced since the guard started.
	if err := checkWrapper(g.self); err != nil {
		return err
	}
	if g.family.UID == 0 {
		g.kill("left over from the last job")
		return nil // the account is a person's; its files are not ours to delete
	}
	for range 100 {
		g.refresh()
		left := 0
		for _, pid := range guard.PIDs(g.members) {
			if pid != caller {
				left++
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if left == 0 {
			g.wipeKernel()
			return guard.Wipe(g.family.UID, guard.SharedDirs, guard.UserDirs, g.c.Execute, dir)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("processes of the last job cannot be killed")
}

// wipeKernel removes what the account has left in the kernel and in launchd.
func (g *keeper) wipeKernel() {
	// Launchd would start again whatever the account had registered with it.
	_ = exec.Command("/bin/launchctl", "bootout", "user/"+strconv.Itoa(g.family.UID)).Run()
	out, err := exec.Command("/usr/bin/ipcs").Output()
	if left := guard.Segments(string(out), g.c.JobUser); err == nil && len(left) > 0 {
		_ = exec.Command("/usr/bin/ipcrm", left...).Run()
	}
}

// ask sends a request to the guard and waits until it is granted.
func ask(socket, request string) error {
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	if _, err := fmt.Fprintln(conn, request); err != nil {
		return err
	}
	answer, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if answer = strings.TrimSpace(answer); answer != "ok" {
		return errors.New(answer)
	}
	return nil
}

func peer(conn *net.UnixConn) (uid, pid int, err error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var inner error
	err = raw.Control(func(fd uintptr) { uid, pid, inner = peerOf(int(fd)) })
	return uid, pid, errors.Join(err, inner)
}

func freeMB(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize) >> 20
}

func replace(name, text string) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".new-")
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	err = errors.Join(err, f.Chmod(0o644), f.Close())
	if err == nil {
		err = os.Rename(f.Name(), name)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
