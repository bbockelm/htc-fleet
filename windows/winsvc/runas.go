//go:build windows

package winsvc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// outputGrace is how long runAs reads the output after the program ends: a
// program that it started may keep the output open.
const outputGrace = 5 * time.Second

// exitStatus is how a program that runAs started ended.
type exitStatus uint32

func (e exitStatus) Error() string {
	if e >= 0x80000000 {
		return fmt.Sprintf("exit status %#x", uint32(e))
	}
	return fmt.Sprintf("exit status %d", uint32(e))
}

// runAs runs argv as the account of token, in dir with env, and returns what
// it wrote to its standard output and error. Its standard input is NUL.
//
// The program gets the window station of the token's own logon session, which
// Windows makes for it. os/exec leaves it to inherit that of this process, and
// where the account may not use that one, as under Windows Installer's custom
// action, user32 does not start in the program, which ends with 0xc0000142.
func runAs(ctx context.Context, token windows.Token, dir string, env, argv []string) ([]byte, error) {
	app, err := windows.UTF16PtrFromString(argv[0])
	if err != nil {
		return nil, err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(argv))
	if err != nil {
		return nil, err
	}
	wdir, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, err
	}
	block, err := envBlock(env)
	if err != nil {
		return nil, err
	}
	// "" and not nil: the logon session's own window station.
	desktop, err := windows.UTF16PtrFromString("")
	if err != nil {
		return nil, err
	}

	inherit := &windows.SecurityAttributes{InheritHandle: 1}
	inherit.Length = uint32(unsafe.Sizeof(*inherit))
	var r, w windows.Handle
	if err := windows.CreatePipe(&r, &w, inherit, 0); err != nil {
		return nil, fmt.Errorf("CreatePipe: %w", err)
	}
	if err := windows.SetHandleInformation(r, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		_ = windows.CloseHandle(r)
		_ = windows.CloseHandle(w)
		return nil, err
	}
	out := os.NewFile(uintptr(r), "output")
	nul, err := windows.CreateFile(windows.StringToUTF16Ptr("NUL"), windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, inherit, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		_ = windows.CloseHandle(w)
		_ = out.Close()
		return nil, fmt.Errorf("NUL: %w", err)
	}

	pi, err := startAs(token, app, cmdline, wdir, block, desktop, nul, w)
	// The program has its own copies now; the output ends when it lets go.
	_ = windows.CloseHandle(nul)
	_ = windows.CloseHandle(w)
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(pi.Process) }()

	said := &output{}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		defer func() { _ = out.Close() }()
		_, _ = io.Copy(said, out)
	}()
	exited := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = windows.TerminateProcess(pi.Process, 1)
		case <-exited:
		}
	}()
	_, werr := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
	close(exited)
	// The output is read on, and closed, once the last program lets go.
	select {
	case <-copied:
	case <-time.After(outputGrace):
	}
	if werr != nil {
		return said.Bytes(), werr
	}
	var code uint32
	if err := windows.GetExitCodeProcess(pi.Process, &code); err != nil {
		return said.Bytes(), err
	}
	if ctx.Err() != nil {
		return said.Bytes(), ctx.Err()
	}
	if code != 0 {
		return said.Bytes(), exitStatus(code)
	}
	return said.Bytes(), nil
}

// output is what a program writes, which may be read while it is written.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

// Bytes is a copy of what has been written so far.
func (o *output) Bytes() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return bytes.Clone(o.buf.Bytes())
}

// startAs starts the program with the two handles, and only those, inherited
// as its standard input, and its output and error.
func startAs(token windows.Token, app, cmdline, dir *uint16, env []uint16, desktop *uint16, in, out windows.Handle) (*windows.ProcessInformation, error) {
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, err
	}
	defer attrs.Delete()
	handles := []windows.Handle{in, out}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		return nil, err
	}
	si := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Desktop: desktop, Flags: windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW, ShowWindow: windows.SW_HIDE,
			StdInput: in, StdOutput: out, StdErr: out,
		},
		ProcThreadAttributeList: attrs.List(),
	}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, app, cmdline, nil, nil, true,
		windows.CREATE_UNICODE_ENVIRONMENT|windows.EXTENDED_STARTUPINFO_PRESENT|createNoWindow,
		&env[0], dir, &si.StartupInfo, &pi); err != nil {
		return nil, fmt.Errorf("CreateProcessAsUser: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	return &pi, nil
}

// envBlock is env as CreateProcess takes it.
func envBlock(env []string) ([]uint16, error) {
	var block []uint16
	for _, kv := range env {
		u, err := windows.UTF16FromString(kv)
		if err != nil {
			return nil, err
		}
		block = append(block, u...) // with its terminating 0
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	return append(block, 0), nil
}

// where says, for remove.log, in what this process runs and what runAs
// gives a program of the session.
func (s *Session) where() string {
	var b strings.Builder
	b.WriteString("This process:")
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err == nil {
		fmt.Fprintf(&b, " session %d,", session)
	}
	runtime.LockOSThread()
	station, _, _ := procGetProcessWindowStation.Call()
	desktop, _, _ := procGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	runtime.UnlockOSThread()
	fmt.Fprintf(&b, " window station %q, desktop %q,", objectName(station), objectName(desktop))
	var job int32
	if r, _, err := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&job))); r == 0 {
		fmt.Fprintf(&b, " in a job: %v.", err)
	} else {
		fmt.Fprintf(&b, " in a job: %v.", job != 0)
	}
	b.WriteString(" htc-fleet's environment:")
	env, err := s.Token.Environ(false)
	if err != nil {
		fmt.Fprintf(&b, " %v", err)
	}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "USERPROFILE", "LOCALAPPDATA", "APPDATA", "TEMP", "USERNAME", "SYSTEMROOT", "PATH":
			fmt.Fprintf(&b, "\n  %s=%s", name, value)
		default:
			fmt.Fprintf(&b, "\n  %s", name)
		}
	}
	return b.String()
}

// objectName is the name of a window station or desktop.
func objectName(h uintptr) string {
	if h == 0 {
		return "(none)"
	}
	const uoiName = 2
	buf := make([]uint16, 256)
	var need uint32
	r, _, err := procGetUserObjectInformationW.Call(h, uoiName, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&need)))
	if r == 0 {
		return "(" + err.Error() + ")"
	}
	return windows.UTF16ToString(buf)
}
