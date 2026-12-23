package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/macmini/condorlog"
)

// What follow-logs copies of the logs it finds when it starts: enough of
// MasterLog to show why the last condor_master ended, and of StartLog, CcbLog
// and CollectorRelayLog what the startd, htc-ccb and the relay last said.
const (
	masterLines = 50
	startLines  = 20
	ccbLines    = 20
)

// The logs of htc-ccb, which is there with USE_OUTBOUND_CCB, and of htc-mac
// collector-relay. Their lines do not say their level in HTCondor's way.
const (
	ccbLog   = "CcbLog"
	relayLog = "CollectorRelayLog"
)

// starterLog is the name of a starter's log: StarterLog.slot1, or another
// name before .slot1 when the slot has a type.
var starterLog = regexp.MustCompile(`^[A-Za-z0-9_]+Log\.slot[0-9]+(_[0-9]+)?$`)

// followLogs copies HTCondor's logs to standard output, line by line, until
// the process that started it has ended. start-condor starts it just before
// it becomes condor_master, so that the lines go to the log of the launchd
// job that runs HTCondor, which htc-zygote sends to the fleet service.
func followLogs() error {
	parent := os.Getppid()
	program, err := os.Executable()
	if err == nil {
		program, err = filepath.EvalSymlinks(program)
	}
	if err != nil {
		return err
	}
	return follow(condorTools{dir: filepath.Dir(filepath.Dir(program))}, os.Stdout, time.Second, func() bool { return os.Getppid() == parent })
}

// follow copies the logs that HTCondor's configuration names to out, every
// interval, while alive says so.
func follow(tools condorTools, out io.Writer, interval time.Duration, alive func() bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), reportLimit)
	text, err := tools.run(ctx, "condor_config_val", "MASTER_LOG", "STARTD_LOG")
	cancel()
	if err != nil {
		return err
	}
	paths := strings.Split(strings.TrimSpace(text), "\n")
	for i := range paths {
		paths[i] = strings.TrimSpace(paths[i])
	}
	if len(paths) != 2 || !filepath.IsAbs(paths[0]) || !filepath.IsAbs(paths[1]) {
		return fmt.Errorf("condor_config_val names the logs %q", text)
	}
	dir := filepath.Dir(paths[1])
	if err := becomeOwner(dir); err != nil {
		return err
	}
	fl := &condorlog.Follower{
		Out: out,
		Sources: []condorlog.Source{
			{Name: filepath.Base(paths[0]), Path: paths[0], Lines: masterLines},
			{Name: filepath.Base(paths[1]), Path: paths[1], Lines: startLines, Default: true},
		},
		Find: func() []condorlog.Source { return foundLogs(dir) },
	}
	return fl.Run(context.Background(), interval, alive)
}

// foundLogs names the starters' logs in dir, htc-ccb's and the relay's.
func foundLogs(dir string) []condorlog.Source {
	entries, _ := os.ReadDir(dir)
	var found []condorlog.Source
	for _, e := range entries {
		switch {
		case starterLog.MatchString(e.Name()):
			found = append(found, condorlog.Source{Name: e.Name(), Path: filepath.Join(dir, e.Name()), Default: true})
		case e.Name() == ccbLog || e.Name() == relayLog:
			found = append(found, condorlog.Source{Name: e.Name(), Path: filepath.Join(dir, e.Name()), Lines: ccbLines})
		}
	}
	return found
}

// becomeOwner makes a process of root's the user and group that own dir, so
// that it reads the logs there with no more rights than the daemons that
// write them: a link in dir to another file then shows nothing more.
func becomeOwner(dir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot tell who owns " + dir)
	}
	if st.Uid == 0 {
		return nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	if err := syscall.Setuid(uid); err != nil {
		return err
	}
	if os.Geteuid() != uid || os.Getegid() != gid {
		return fmt.Errorf("still user %d and group %d, not %d and %d", os.Geteuid(), os.Getegid(), uid, gid)
	}
	return nil
}
