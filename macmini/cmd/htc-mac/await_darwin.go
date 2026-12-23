package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// What the shared port writes to its log once it is registered with the
// pool's CCB.
const ccbRegistered = "CCBListener: registered with CCB server"

// ready.conf once the Mac is registered with the pool's CCB. start-condor
// writes it with no daemons.
const readyConf = "HTC_MAC_READY_DAEMONS = , STARTD\n"

// awaitRemind is how often awaitCCB says again that it waits.
const awaitRemind = 5 * time.Minute

// awaitCCB starts the startd once the shared port is registered with the
// pool's CCB through htc-ccb. start-condor starts it, with USE_OUTBOUND_CCB,
// just before it becomes condor_master, which starts without the startd.
func awaitCCB() error {
	parent := os.Getppid()
	program, err := os.Executable()
	if err == nil {
		program, err = filepath.EvalSymlinks(program)
	}
	if err != nil {
		return err
	}
	tools := condorTools{dir: filepath.Dir(filepath.Dir(program))}
	ctx, cancel := context.WithTimeout(context.Background(), reportLimit)
	text, err := tools.run(ctx, "condor_config_val", "HTC_MAC_READY_FILE", "SHARED_PORT_DAEMON_AD_FILE", "SHARED_PORT_LOG", "CCB_OUTBOUND_NEXT_HOP")
	cancel()
	if err != nil {
		return err
	}
	values := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(values) != 4 {
		return fmt.Errorf("condor_config_val says %q", text)
	}
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	for _, path := range values[:3] {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("condor_config_val says %q", text)
		}
	}
	w := &ccbWait{
		ready: values[0], ad: values[1], log: values[2], hop: values[3],
		out:   os.Stdout,
		alive: func() bool { return os.Getppid() == parent },
		hup:   func() error { return syscall.Kill(parent, syscall.SIGHUP) },
	}
	return w.run(time.Second, awaitRemind)
}

// ccbWait waits for the shared port's address to name the pool's CCB, then
// writes ready.conf and has condor_master read its configuration again.
type ccbWait struct {
	ready, ad, log, hop string
	out                 io.Writer
	alive               func() bool  // whether condor_master still runs
	hup                 func() error // SIGHUP to condor_master

	logID  [2]uint64 // the device and inode of the shared port's log
	logPos int64
	part   []byte // the start of a line not yet ended
}

// run polls every interval, and says every remind that it still waits.
func (w *ccbWait) run(interval, remind time.Duration) error {
	hop := w.hop
	if hop == "" {
		hop = "CCB_OUTBOUND_NEXT_HOP, which is empty"
	}
	waiting := "waiting for the pool's CCB, through the tunnel to " + hop + ", to start the startd"
	// The shared port's log so far is of an earlier run.
	w.skipLog()
	_, _ = fmt.Fprintln(w.out, waiting)
	said := time.Now()
	for w.alive() {
		if adNamesCCB(w.ad) {
			if err := writeConf(w.ready, readyConf); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(w.out, "registered with the pool's CCB; starting the startd")
			if !w.alive() {
				return nil
			}
			return w.hup()
		}
		// The shared port writes its address again when it reads its
		// configuration, and otherwise only every 5 minutes.
		if w.registered() {
			if err := w.hup(); err != nil {
				return err
			}
		}
		if time.Since(said) >= remind {
			_, _ = fmt.Fprintln(w.out, "still "+waiting)
			said = time.Now()
		}
		time.Sleep(interval)
	}
	return nil
}

// skipLog passes over what the shared port's log holds now.
func (w *ccbWait) skipLog() {
	f, info, err := openOwn(w.log)
	if err != nil {
		return
	}
	_ = f.Close()
	w.logID, w.logPos = fileID(info), info.Size()
}

func fileID(info os.FileInfo) [2]uint64 {
	st, _ := info.Sys().(*syscall.Stat_t)
	return [2]uint64{uint64(st.Dev), st.Ino} //nolint:gosec // a device number is not negative
}

// registered reads what the shared port has added to its log, and says
// whether it registered with a CCB there.
func (w *ccbWait) registered() bool {
	f, info, err := openOwn(w.log)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if id := fileID(info); id != w.logID || info.Size() < w.logPos {
		w.logID, w.logPos, w.part = id, 0, nil
	}
	if _, err := f.Seek(w.logPos, io.SeekStart); err != nil {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return false
	}
	w.logPos += int64(len(b))
	b = append(w.part, b...)
	end := bytes.LastIndexByte(b, '\n')
	w.part = append([]byte(nil), b[end+1:]...)
	if len(w.part) > 64<<10 {
		w.part = nil
	}
	return end >= 0 && bytes.Contains(b[:end], []byte(ccbRegistered))
}

// adNamesCCB says whether the shared port's address in its ad names a CCB.
func adNamesCCB(path string) bool {
	f, _, err := openOwn(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(b)) {
		name, value, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(name), "MyAddress") && strings.Contains(value, "CCBID=") {
			return true
		}
	}
	return false
}

// openOwn opens a file that HTCondor's account writes, if it is a file of
// its own: not a link, and not a second name of another file.
func openOwn(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // HTCondor's, as configured
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New(path + " is not a file")
	}
	if err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
			err = errors.New(path + " has more than one name")
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// writeConf replaces the file at path with text.
func writeConf(path, text string) error {
	next := path + ".new"
	_ = os.Remove(next)
	if err := os.WriteFile(next, []byte(text), 0o644); err != nil { //nolint:gosec // HTCondor reads it
		return err
	}
	return os.Rename(next, path)
}
