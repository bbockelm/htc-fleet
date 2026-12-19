//go:build windows

package winsvc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/bbockelm/htc-fleet/windows/service"
)

// PipeName is the service's pipe.
const PipeName = `\\.\pipe\htc-wsl`

// pipeSDDL lets the system and the administrators do anything, and
// signed-in users read and write but not make instances of the pipe
// (0x12008b is FILE_GENERIC_READ and FILE_WRITE_DATA). htc-fleet signs in
// as a batch job, so it is not among them.
const pipeSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x12008b;;;IU)"

// ServePipe answers the pipe's clients until ctx ends.
func ServePipe(ctx context.Context, s *service.Service, logf func(string, ...any)) error {
	sd, err := windows.SecurityDescriptorFromString(pipeSDDL)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	name, err := windows.UTF16PtrFromString(PipeName)
	if err != nil {
		return err
	}
	go func() {
		// Wake the ConnectNamedPipe that waits.
		<-ctx.Done()
		if f, err := DialPipe(); err == nil {
			_ = f.Close()
		}
	}()
	first := true
	for {
		flags := uint32(windows.PIPE_ACCESS_DUPLEX)
		if first {
			// Fails if another process made the pipe first.
			flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
		}
		h, err := windows.CreateNamedPipe(name, flags,
			windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
			windows.PIPE_UNLIMITED_INSTANCES, 64<<10, 64<<10, 0, &sa)
		if err != nil {
			return fmt.Errorf("making %s: %w", PipeName, err)
		}
		first = false
		err = windows.ConnectNamedPipe(h, nil)
		if ctx.Err() != nil {
			_ = windows.CloseHandle(h)
			return nil
		}
		if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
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
	}
	return c, nil
}

// DialPipe connects to the service's pipe.
func DialPipe() (*os.File, error) {
	name, err := windows.UTF16PtrFromString(PipeName)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			return os.NewFile(uintptr(h), PipeName), nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
				return nil, errors.New("the htc-wsl service is not running")
			}
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}
