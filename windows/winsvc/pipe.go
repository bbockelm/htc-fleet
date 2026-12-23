//go:build windows

package winsvc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/htcondor/htc-fleet/windows/service"
)

// pipePrefix begins the name of the service's pipe. The rest is random and
// new each time the service starts.
const pipePrefix = `\\.\pipe\htc-wsl-`

// PipeKey is the registry key, under HKEY_LOCAL_MACHINE, whose value PipeValue
// names the service's pipe while it runs. Only the system and the
// administrators may change it.
const (
	PipeKey   = `SOFTWARE\HTC Fleet\Service`
	PipeValue = "Pipe"
)

// pipeKeySDDL is the security of PipeKey: the administrators own it, the
// system and the administrators may change it, and the users read it.
const pipeKeySDDL = "O:BAD:P(A;CI;KA;;;SY)(A;CI;KA;;;BA)(A;CI;KR;;;BU)"

// pipeSDDL makes the system the pipe's owner, which clients check, and lets
// the system and the administrators do anything, and signed-in users read
// and write but not make instances of the pipe (0x12008b is
// FILE_GENERIC_READ and FILE_WRITE_DATA). htc-fleet signs in as a batch
// job, so it is not among them.
const pipeSDDL = "O:SYD:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x12008b;;;IU)"

// ServePipe answers the pipe's clients until ctx ends. It makes the pipe
// under a new name, and names it in PipeKey; clients find it there.
func ServePipe(ctx context.Context, s *service.Service, logf func(string, ...any)) error {
	return servePipe(ctx, s, logf, pipePlaces{key: PipeKey, newName: newPipeName, sddl: pipeSDDL})
}

// pipePlaces are where servePipe puts the pipe and its name. Tests change
// them.
type pipePlaces struct {
	key     string // under HKEY_LOCAL_MACHINE
	newName func() (string, error)
	sddl    string // the pipe's security; empty is the default
}

// newPipeName is a name that nobody can know beforehand.
func newPipeName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return pipePrefix + hex.EncodeToString(b[:]), nil
}

// maxPipeNames is how many names the service tries before it gives up.
const maxPipeNames = 20

// firstPipe makes the first instance of the pipe, under a name that no other
// process has taken.
func firstPipe(newName func() (string, error), sa *windows.SecurityAttributes) (windows.Handle, string, error) {
	var errs []error
	for range maxPipeNames {
		name, err := newName()
		if err != nil {
			return 0, "", err
		}
		h, err := makePipe(name, true, sa)
		if err == nil {
			return h, name, nil
		}
		if !errors.Is(err, errPipeTaken) {
			return 0, "", err
		}
		errs = append(errs, err)
	}
	return 0, "", errors.Join(errs...)
}

func servePipe(ctx context.Context, s *service.Service, logf func(string, ...any), places pipePlaces) error {
	var sa *windows.SecurityAttributes
	if places.sddl != "" {
		sd, err := windows.SecurityDescriptorFromString(places.sddl)
		if err != nil {
			return err
		}
		sa = &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	}
	h, name, err := firstPipe(places.newName, sa)
	if err != nil {
		return err
	}
	if err := publishPipe(places.key, name); err != nil {
		_ = windows.CloseHandle(h)
		return fmt.Errorf("naming the pipe in HKEY_LOCAL_MACHINE\\%s: %w", places.key, err)
	}
	defer func() {
		if err := unpublishPipe(places.key, name); err != nil {
			logf("the pipe's name in the registry: %v", err)
		}
	}()
	go func() {
		// Wake the ConnectNamedPipe that waits.
		<-ctx.Done()
		if h, err := dialPipe(name); err == nil {
			_ = windows.CloseHandle(h)
		}
	}()
	for {
		err = connect(h)
		if ctx.Err() != nil {
			_ = windows.CloseHandle(h)
			return nil
		}
		if err != nil {
			_ = windows.CloseHandle(h)
		} else {
			go serveClient(ctx, s, logf, h, name)
		}
		if h, err = makePipe(name, false, sa); err != nil {
			return err
		}
	}
}

// serveClient answers one client. It knows the client by its token, which it
// reads once the client has sent something.
func serveClient(ctx context.Context, s *service.Service, logf func(string, ...any), h windows.Handle, name string) {
	f := os.NewFile(uintptr(h), name)
	defer func() { _ = f.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = windows.CancelIoEx(h, nil) })
	defer stop()
	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if err != nil {
		return
	}
	c, err := identify(h)
	if err != nil {
		logf("a client of the pipe: %v", err)
		return
	}
	rw := struct {
		io.Reader
		io.Writer
	}{io.MultiReader(bytes.NewReader(buf[:n]), f), f}
	if err := s.Serve(ctx, rw, c); err != nil && ctx.Err() == nil {
		logf("%s: %v", c.User, err)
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

// errPipeTaken is a pipe that another process made first.
var errPipeTaken = errors.New("another process already serves it")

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
		return 0, fmt.Errorf("%s: %w: %w", pipe, errPipeTaken, err)
	}
	if err != nil {
		return 0, fmt.Errorf("making %s: %w", pipe, err)
	}
	return h, nil
}

// identify finds who is on the other end of the pipe from the token that the
// client gave the pipe: its session and account, and whether it runs elevated
// as an administrator. The client must have sent something first.
func identify(h windows.Handle) (service.Client, error) {
	token, err := clientToken(h)
	if err != nil {
		return service.Client{}, err
	}
	defer func() { _ = token.Close() }()
	return clientOf(token)
}

// clientOf reads a client from its token.
func clientOf(token windows.Token) (service.Client, error) {
	var session, n uint32
	if err := windows.GetTokenInformation(token, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4, &n); err != nil {
		return service.Client{}, fmt.Errorf("its session: %w", err)
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return service.Client{}, err
	}
	admin, err := token.IsMember(admins)
	if err != nil {
		return service.Client{}, err
	}
	u, err := token.GetTokenUser()
	if err != nil {
		return service.Client{}, fmt.Errorf("its account: %w", err)
	}
	return service.Client{Session: session, Admin: admin, User: account(u.User.Sid),
		System: u.User.Sid.IsWellKnown(windows.WinLocalSystemSid)}, nil
}

// clientToken is the token that the pipe's client gave, at the level it
// chose; clients of this package give it for identification only. The
// thread that takes on the client's identity to read it gives it up again
// before it does anything else, and a thread that cannot give it up ends.
func clientToken(h windows.Handle) (windows.Token, error) {
	type result struct {
		token windows.Token
		err   error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() { done <- r }()
		runtime.LockOSThread()
		if err := impersonateNamedPipeClient(h); err != nil {
			runtime.UnlockOSThread()
			r.err = err
			return
		}
		defer func() {
			if err := windows.RevertToSelf(); err != nil {
				// The thread stays locked, so it ends with this goroutine.
				if r.token != 0 {
					_ = r.token.Close()
				}
				r = result{err: fmt.Errorf("RevertToSelf: %w", err)}
				return
			}
			runtime.UnlockOSThread()
		}()
		var t windows.Token
		if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &t); err != nil {
			r.err = fmt.Errorf("OpenThreadToken: %w", err)
			return
		}
		r.token = t
	}()
	r := <-done
	return r.token, r.err
}

// DialPipe connects to the service's pipe, which PipeKey names, once it knows
// that the service is on the other end.
func DialPipe() (*os.File, error) {
	name, err := servicePipe(PipeKey)
	if err != nil {
		return nil, err
	}
	h, err := dialPipe(name)
	if err != nil {
		return nil, err
	}
	if err := checkServer(h); err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("%s is not the htc-wsl service's, so nothing was sent: %w", name, err)
	}
	return os.NewFile(uintptr(h), name), nil
}

// errNotRunning is a service whose pipe is not there.
var errNotRunning = errors.New("the htc-wsl service is not running")

// servicePipe reads the pipe's name from the registry.
func servicePipe(key string) (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return "", errNotRunning
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = k.Close() }()
	name, _, err := k.GetStringValue(PipeValue)
	if errors.Is(err, registry.ErrNotExist) {
		return "", errNotRunning
	}
	if err != nil {
		return "", err
	}
	if !validPipeName(name) {
		return "", fmt.Errorf("HKEY_LOCAL_MACHINE\\%s names %q, not a pipe of htc-wsl", key, name)
	}
	return name, nil
}

// validPipeName says whether a name is one that newPipeName makes.
func validPipeName(name string) bool {
	rest, ok := strings.CutPrefix(name, pipePrefix)
	if !ok || len(rest) != 32 {
		return false
	}
	_, err := hex.DecodeString(rest)
	return err == nil && strings.ToLower(rest) == rest
}

// publishPipe names the pipe in the registry, and makes the key the system's
// and the administrators' to change.
func publishPipe(key, name string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, key, registry.ALL_ACCESS|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	sd, err := windows.SecurityDescriptorFromString(pipeKeySDDL)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(windows.Handle(k), windows.SE_REGISTRY_KEY,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil); err != nil {
		return fmt.Errorf("its security: %w", err)
	}
	return k.SetStringValue(PipeValue, name)
}

// unpublishPipe takes the pipe's name out of the registry, if it is still
// this one.
func unpublishPipe(key, name string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE|registry.SET_VALUE|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	if v, _, err := k.GetStringValue(PipeValue); err != nil || v != name {
		return nil //nolint:nilerr // another name, or none
	}
	return k.DeleteValue(PipeValue)
}

// RemovePipeKey deletes PipeKey and its parent, for the uninstall.
func RemovePipeKey() error {
	var errs []error
	for _, key := range []string{PipeKey, filepath.Dir(PipeKey)} {
		if err := registry.DeleteKey(registry.LOCAL_MACHINE, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
			errs = append(errs, fmt.Errorf("HKEY_LOCAL_MACHINE\\%s: %w", key, err))
		}
	}
	return errors.Join(errs...)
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
				return 0, errNotRunning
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
