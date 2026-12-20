//go:build windows

package winsvc

import (
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// tracker keeps the signed-in sessions and their helpers, which report each
// session's last input: only a process in the session can read it.
type tracker struct {
	mu       sync.Mutex
	sessions map[uint32]*wsl.Session
	helpers  map[uint32]windows.Handle
	leaving  bool
}

func newTracker() *tracker {
	return &tracker{sessions: map[uint32]*wsl.Session{}, helpers: map[uint32]windows.Handle{}}
}

// refresh reads Windows' sessions, and returns them.
func (t *tracker) refresh(now time.Time) ([]wsl.Session, error) {
	var info *windows.WTS_SESSION_INFO
	var n uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &info, &n); err != nil {
		return nil, fmt.Errorf("WTSEnumerateSessions: %w", err)
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(info)))
	list := unsafe.Slice(info, n)
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[uint32]bool{}
	for _, si := range list {
		if si.State != windows.WTSActive && si.State != windows.WTSDisconnected {
			continue
		}
		if si.SessionID == 0 { // the services'
			continue
		}
		user, domain, locked, err := sessionInfo(si.SessionID)
		if err == nil && user == "" { // nobody signed in to it
			continue
		}
		seen[si.SessionID] = true
		s, ok := t.sessions[si.SessionID]
		if !ok {
			s = &wsl.Session{ID: si.SessionID, Arrived: now}
			t.sessions[si.SessionID] = s
		}
		if err != nil {
			// Who it is, and whether it is locked, are not known: someone at work.
			s.User, s.Locked = fmt.Sprintf("session %d", si.SessionID), false
		} else {
			s.User, s.Locked = domain+`\`+user, locked
		}
		s.Disconnected = si.State == windows.WTSDisconnected
	}
	for id := range t.sessions {
		if !seen[id] {
			delete(t.sessions, id)
		}
	}
	out := make([]wsl.Session, 0, len(t.sessions))
	for _, s := range t.sessions {
		out = append(out, *s)
	}
	return out, nil
}

// input is a helper's report.
func (t *tracker) input(id uint32, idle time.Duration, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.sessions[id]; ok {
		s.Input = now.Add(-idle)
		s.Reported = now
	}
}

// startHelpers starts the helper in each session that has none running.
func (t *tracker) startHelpers(log func(string, ...any)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, h := range t.helpers {
		if ev, _ := windows.WaitForSingleObject(h, 0); ev != uint32(windows.WAIT_TIMEOUT) {
			_ = windows.CloseHandle(h)
			delete(t.helpers, id)
		}
	}
	for id, s := range t.sessions {
		if _, ok := t.helpers[id]; ok || s.Disconnected {
			continue
		}
		h, err := startHelper(id)
		if err != nil {
			log("starting the helper in session %d: %v", id, err)
			continue
		}
		t.helpers[id] = h
	}
}

// stopHelpers ends the helpers, which otherwise end when their session
// does, or a minute after the service.
func (t *tracker) stopHelpers() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, h := range t.helpers {
		_ = windows.TerminateProcess(h, 0)
		_ = windows.CloseHandle(h)
		delete(t.helpers, id)
	}
}

// startHelper starts "htc-wsl session" as the user of a session, on the
// session's desktop.
func startHelper(session uint32) (windows.Handle, error) {
	var token windows.Token
	if err := windows.WTSQueryUserToken(session, &token); err != nil {
		return 0, fmt.Errorf("WTSQueryUserToken: %w", err)
	}
	defer func() { _ = token.Close() }()
	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, token, false); err != nil {
		return 0, fmt.Errorf("CreateEnvironmentBlock: %w", err)
	}
	defer func() { _ = windows.DestroyEnvironmentBlock(env) }()
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.EscapeArg(exe) + " session")
	if err != nil {
		return 0, err
	}
	desktop, err := windows.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return 0, err
	}
	si := windows.StartupInfo{Desktop: desktop, Flags: windows.STARTF_USESHOWWINDOW, ShowWindow: windows.SW_HIDE}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, app, cmdline, nil, nil, false,
		windows.CREATE_UNICODE_ENVIRONMENT|createNoWindow, env, nil, &si, &pi); err != nil {
		return 0, fmt.Errorf("CreateProcessAsUser: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	return pi.Process, nil
}

// Helper is the command "session": it tells the service, each second, how
// long the session's user has been idle. It ends when the service has been
// gone a minute; the service starts it again.
func Helper() error {
	var since time.Time // when the service was last found gone
	for {
		connected, err := helperOnce()
		if connected {
			since = time.Time{}
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) > time.Minute {
			return fmt.Errorf("the service is gone: %w", err)
		}
		time.Sleep(time.Second)
	}
}

// helperOnce reports over one connection, until it fails.
func helperOnce() (connected bool, err error) {
	f, err := DialPipe()
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	for {
		last, err := lastInput()
		if err != nil {
			return true, err
		}
		idle := uint32(tickCount64()) - last //nolint:gosec // GetLastInputInfo's ticks wrap at 2^32 ms; so does this
		r := wsl.NewReport("input").Set("IdleMs", fmt.Sprint(idle))
		if err := r.Encode(f); err != nil {
			return true, err
		}
		time.Sleep(time.Second)
	}
}
