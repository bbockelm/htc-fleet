//go:build windows

package winsvc

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows/svc"

	"github.com/bbockelm/htc-fleet/windows/service"
)

// ServiceName is the Windows service's name.
const ServiceName = "htc-wsl"

// MaxLog is how large the log grows before it starts again, the previous
// one kept as htc-wsl.log.old.
const MaxLog = 8 << 20

// logFile is the service's log, which starts again when it grows too large.
type logFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func openLog(path string) (*logFile, error) {
	if err := mkdirACL(filepath.Dir(path), sddlAdmins); err != nil {
		return nil, err
	}
	l := &logFile{path: path}
	return l, l.open()
}

func (l *logFile) open() error {
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // the service's log
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.f, l.size = f, info.Size()
	return nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.size+int64(len(p)) > MaxLog {
		_ = l.f.Close()
		_ = os.Rename(l.path, l.path+".old")
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// handler is the Windows service.
type handler struct {
	p Paths
}

// RunService runs as the Windows service.
func RunService() error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	return svc.Run(ServiceName, &handler{p: p})
}

// Execute is the service, for package svc.
func (h *handler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	lf, err := openLog(h.p.Log)
	if err != nil {
		return true, 1
	}
	logger := log.New(lf, "", log.LstdFlags|log.LUTC)
	logger.Printf("htc-wsl starting")
	key, err := service.ReportingKey(filepath.Join(h.p.State, "reporting.key"))
	if err != nil {
		logger.Printf("the reporting key: %v", err)
		return true, 2
	}
	plat, err := NewPlatform(h.p, logger, key)
	if err != nil {
		logger.Printf("%v", err)
		return true, 3
	}
	defer plat.Close()
	s := service.New(plat, logger)
	d := &service.Distresser{Key: key, Machine: plat.Machine, Client: &http.Client{Timeout: time.Minute},
		Logs: func() []string { lines, _ := tail(h.p.Log, 50); return lines }}
	s.Distress = d.Send

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { s.Run(ctx) })
	// Without its pipe the service cannot be told anything, so it stops.
	pipeFailed := make(chan error, 1)
	wg.Go(func() {
		if err := ServePipe(ctx, s, logger.Printf); err != nil {
			pipeFailed <- err
		}
	})
	if stop, err := watchHost(s.Poke); err != nil {
		logger.Printf("watching Windows' networks: %v", err)
	} else {
		defer stop()
	}

	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown |
		svc.AcceptSessionChange | svc.AcceptPowerEvent}
	var code uint32
loop:
	for {
		var r svc.ChangeRequest
		var ok bool
		select {
		case r, ok = <-requests:
			if !ok {
				break loop
			}
		case err := <-pipeFailed:
			logger.Printf("the pipe: %v", err)
			code = 4
			break loop
		}
		switch r.Cmd {
		case svc.Interrogate:
			status <- r.CurrentStatus
		case svc.SessionChange, svc.PowerEvent:
			s.Poke()
		case svc.PreShutdown:
			// The owner counts as here, so that htc-zygote stops the jobs
			// while Windows still runs.
			plat.Leaving()
			s.Poke()
			status <- svc.Status{State: svc.StopPending, WaitHint: 20000}
			s.WaitReported(ctx, 15*time.Second)
			break loop
		case svc.Stop, svc.Shutdown:
			break loop
		}
	}
	status <- svc.Status{State: svc.StopPending, WaitHint: 20000}
	logger.Printf("htc-wsl stopping")
	cancel()
	wg.Wait()
	return code != 0, code
}
