//go:build windows

package winsvc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/bbockelm/htc-fleet/windows/service"
)

// PipeName is the service's pipe.
const PipeName = `\\.\pipe\htc-wsl`

// pipeSDDL makes the system the pipe's owner, which clients check, and lets
// the system and the administrators do anything, and signed-in users read
// and write but not make instances of the pipe (0x12008b is
// FILE_GENERIC_READ and FILE_WRITE_DATA). htc-fleet signs in as a batch
// job, so it is not among them.
const pipeSDDL = "O:SYD:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x12008b;;;IU)"

// ServePipe answers the pipe's clients until ctx ends.
func ServePipe(ctx context.Context, s *service.Service, logf func(string, ...any)) error {
	sd, err := windows.SecurityDescriptorFromString(pipeSDDL)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	first := true
	for {
		h, err := makePipe(PipeName, first, &sa)
		if err != nil {
			return err
		}
		if first {
			go func() {
				// Wake the ConnectNamedPipe that waits.
				<-ctx.Done()
				if h, err := dialPipe(PipeName); err == nil {
					_ = windows.CloseHandle(h)
				}
			}()
		}
		first = false
		err = connect(h)
		if ctx.Err() != nil {
			_ = windows.CloseHandle(h)
			return nil
		}
		if err != nil {
			_ = windows.CloseHandle(h)
			continue
		}
		c, err := identify(h)
		if err != nil {
			logf("a client of the pipe: %v", err)
			_ = windows.DisconnectNamedPipe(h)
			_ = windows.CloseHandle(h)
			continue
		}
		f := os.NewFile(uintptr(h), PipeName)
		go func() {
			defer func() { _ = f.Close() }()
			stop := context.AfterFunc(ctx, func() { _ = windows.CancelIoEx(h, nil) })
			defer stop()
			if err := s.Serve(ctx, f, c); err != nil && ctx.Err() == nil {
				logf("%s: %v", c.User, err)
			}
		}()
	}
}

// connect waits for a client of an instance of the pipe.
func connect(h windows.Handle) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(ev) }()
	o := windows.Overlapped{HEvent: ev}
	err = windows.ConnectNamedPipe(h, &o)
	if errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return nil // the client came first
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	var n uint32
	return windows.GetOverlappedResult(h, &o, &n, true)
}

// makePipe makes an instance of the pipe. The first must be the pipe's
// first: if another process has made the pipe, this fails.
func makePipe(pipe string, first bool, sa *windows.SecurityAttributes) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		return 0, err
	}
	// Overlapped, so that a client's command answers while the next request
	// is read: on a handle without it, Windows does one at a time.
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	h, err := windows.CreateNamedPipe(name, flags,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		windows.PIPE_UNLIMITED_INSTANCES, 64<<10, 64<<10, 0, sa)
	if first && (errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PIPE_BUSY)) {
		return 0, fmt.Errorf("another process already serves %s, so htc-wsl cannot: %w", pipe, err)
	}
	if err != nil {
		return 0, fmt.Errorf("making %s: %w", pipe, err)
	}
	return h, nil
}

// identify finds who is on the other end of the pipe: the client process's
// session and account, and whether it runs elevated as an administrator.
func identify(h windows.Handle) (service.Client, error) {
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(h, &pid); err != nil {
		return service.Client{}, err
	}
	session, err := pipeClientSession(h)
	if err != nil {
		return service.Client{}, err
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return service.Client{}, err
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	var primary windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &primary); err != nil {
		return service.Client{}, err
	}
	defer func() { _ = primary.Close() }()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(primary, windows.TOKEN_QUERY, nil, windows.SecurityIdentification,
		windows.TokenImpersonation, &imp); err != nil {
		return service.Client{}, err
	}
	defer func() { _ = imp.Close() }()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return service.Client{}, err
	}
	admin, err := imp.IsMember(admins)
	if err != nil {
		return service.Client{}, err
	}
	c := service.Client{Session: session, Admin: admin}
	if u, err := primary.GetTokenUser(); err == nil {
		c.User = account(u.User.Sid)
		c.System = u.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
	}
	return c, nil
}

// DialPipe connects to the service's pipe, once it knows that the service
// is on the other end.
func DialPipe() (*os.File, error) {
	h, err := dialPipe(PipeName)
	if err != nil {
		return nil, err
	}
	if err := checkServer(h); err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("%s is not the htc-wsl service's, so nothing was sent: %w", PipeName, err)
	}
	return os.NewFile(uintptr(h), PipeName), nil
}

func dialPipe(pipe string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		return 0, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			return h, nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
				return 0, errors.New("the htc-wsl service is not running")
			}
			return 0, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// checkServer makes sure that the service made the pipe. The pipe must
// belong to the system account: only the system, and a process with the
// privilege to restore files, can give an object to another account
// (https://learn.microsoft.com/en-us/windows/win32/secauthz/privilege-constants).
// Where this process may look at the server's process, as an administrator
// may, that process must also run as the system account, from the
// service's program.
func checkServer(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("its owner cannot be read: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("its owner cannot be read: %w", err)
	}
	if owner == nil {
		return errors.New("it has no owner")
	}
	if !owner.IsWellKnown(windows.WinLocalSystemSid) {
		return fmt.Errorf("it belongs to %s, not to the system account", account(owner))
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		return fmt.Errorf("its server cannot be found: %w", err)
	}
	user, image, err := processIdentity(pid)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// Only the system and the administrators may look at the
		// service's process.
		return nil
	}
	if err != nil {
		return fmt.Errorf("its server, process %d: %w", pid, err)
	}
	if !user.IsWellKnown(windows.WinLocalSystemSid) {
		return fmt.Errorf("its server, process %d, runs as %s, not as the system account", pid, account(user))
	}
	if want, err := serviceProgram(); err == nil && !samePath(image, want) {
		return fmt.Errorf("its server, process %d, runs %s, not %s", pid, image, want)
	}
	return nil
}

// processIdentity is the account a process runs as and its program.
func processIdentity(pid uint32) (*windows.SID, string, error) {
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	var token windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &token); err != nil {
		return nil, "", err
	}
	defer func() { _ = token.Close() }()
	u, err := token.GetTokenUser()
	if err != nil {
		return nil, "", err
	}
	user, err := u.User.Sid.Copy()
	if err != nil {
		return nil, "", err
	}
	var buf [windows.MAX_LONG_PATH]uint16
	size := uint32(windows.MAX_LONG_PATH)
	if err := windows.QueryFullProcessImageName(proc, 0, &buf[0], &size); err != nil {
		return nil, "", err
	}
	return user, windows.UTF16ToString(buf[:size]), nil
}

// serviceProgram is the program that the htc-wsl service runs.
func serviceProgram() (string, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseServiceHandle(scm) }()
	name, err := windows.UTF16PtrFromString(ServiceName)
	if err != nil {
		return "", err
	}
	h, err := windows.OpenService(scm, name, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseServiceHandle(h) }()
	var need uint32
	err = windows.QueryServiceConfig(h, nil, 0, &need)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return "", fmt.Errorf("querying %s: %w", ServiceName, err)
	}
	buf := make([]byte, need)
	cfg := (*windows.QUERY_SERVICE_CONFIG)(unsafe.Pointer(&buf[0])) //nolint:gosec // QueryServiceConfig fills buf with this struct
	if err := windows.QueryServiceConfig(h, cfg, need, &need); err != nil {
		return "", err
	}
	return programOf(windows.UTF16PtrToString(cfg.BinaryPathName)), nil
}

// programOf is the program of a service's command line, such as
// "C:\Program Files\htc-fleet\htc-wsl.exe" service.
func programOf(command string) string {
	command = strings.TrimSpace(command)
	if rest, ok := strings.CutPrefix(command, `"`); ok {
		program, _, _ := strings.Cut(rest, `"`)
		return program
	}
	if i := strings.Index(strings.ToLower(command), ".exe"); i >= 0 {
		return command[:i+len(".exe")]
	}
	program, _, _ := strings.Cut(command, " ")
	return program
}

// samePath says whether two paths name the same file.
func samePath(a, b string) bool {
	if strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) {
		return true
	}
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	return err == nil && os.SameFile(ia, ib)
}
