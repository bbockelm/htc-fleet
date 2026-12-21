package agent

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

const (
	// wslReports is where htc-wsl-link puts what Windows says, in the
	// distribution of its own that htc-wsl has on a Windows PC.
	wslReports = "/run/htc-wsl"
	// windowsSource is the log of the htc-wsl service.
	windowsSource = "windows"
	windowsLook   = 2 * time.Second
)

// findWSL returns wslReports in htc-wsl's distribution, and nothing anywhere
// else.
func findWSL() string {
	if _, err := os.Stat(wsl.LinkProgram); err != nil {
		return ""
	}
	return wslReports
}

// hostKind is release.HostWSL in htc-wsl's distribution, and empty elsewhere.
func (c *Config) hostKind() string {
	if c.wslDir == "" {
		return ""
	}
	return release.HostWSL
}

// describe is m as this machine reports it: on its platform, and with what
// htc-wsl says of a Windows PC.
func (c *Config) describe(m api.Machine) api.Machine {
	m.Platform = c.hostPlatform()
	return c.describeWindows(m)
}

// describeWindows puts what Windows says of the PC into m, as far as the
// link has told it.
func (c *Config) describeWindows(m api.Machine) api.Machine {
	if c.wslDir == "" {
		return m
	}
	m.Host = release.HostWSL
	path := filepath.Join(c.wslDir, wsl.KindMachine)
	get := func(name string) string { return field(path, name+" = ") }
	maker, model := get("Manufacturer"), get("Model")
	if maker != "" && !strings.HasPrefix(model, maker) {
		model = strings.TrimSpace(maker + " " + model)
	}
	m.Product, m.Serial = model, get("Serial")
	m.WindowsBuild, m.ReportingKey = get("WindowsBuild"), get("ReportingKey")
	if name := get("Hostname"); name != "" {
		m.Hostname = name
	}
	return m
}

// tailPosition is how far a file has been read.
type tailPosition struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
}

// windowsLog reads the log that the link writes, and the file that it
// replaces with a new one when it is large.
type windowsLog struct {
	path  string // the log; the one before it ends in ".old"
	saved string // keeps the position while this program starts again
	at    tailPosition
}

// readWindows sends on what the htc-wsl service logs, until the collector
// closes.
func (c *collector) readWindows(dir, runDir string) {
	w := &windowsLog{path: filepath.Join(dir, "log"), saved: filepath.Join(runDir, "windows-log.json")}
	if err := readJSON(w.saved, &w.at); err != nil {
		c.log.Error("the Windows log is read from its start", "error", err)
		w.at = tailPosition{}
	}
	tick := time.NewTicker(windowsLook)
	defer tick.Stop()
	trouble := ""
	for {
		problem := ""
		err := w.read(c.ctx, func(line string) {
			c.take(windowsSource, "", docker.LogLine{Time: time.Now(), Text: line})
		})
		if err != nil {
			problem = err.Error()
		}
		if problem != trouble {
			trouble = problem
			if problem != "" {
				c.log.Error("the Windows log cannot be read", "error", problem)
			}
		}
		select {
		case <-c.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// read passes on the whole lines that were written since the last time.
func (w *windowsLog) read(ctx context.Context, line func(string)) (err error) {
	f, inode, err := openLog(w.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing was logged yet, or the log is being replaced
	}
	if err != nil {
		return err
	}
	before := w.at
	defer func() {
		err = errors.Join(err, f.Close())
		if w.at != before {
			err = errors.Join(err, writeJSON(w.saved, w.at))
		}
	}()
	if w.at.Inode != inode {
		if err := w.rest(ctx, line); err != nil || ctx.Err() != nil {
			return err
		}
		w.at = tailPosition{Inode: inode}
	}
	return w.lines(ctx, f, line)
}

// rest reads what is left of the log that another took the place of.
func (w *windowsLog) rest(ctx context.Context, line func(string)) error {
	f, inode, err := openLog(w.path + ".old")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if w.at.Inode == inode || w.at.Inode == 0 {
		err = w.lines(ctx, f, line)
	}
	return errors.Join(err, f.Close())
}

// lines passes on the whole lines of f after the position, and moves it.
func (w *windowsLog) lines(ctx context.Context, f *os.File, line func(string)) error {
	if info, err := f.Stat(); err != nil {
		return err
	} else if info.Size() < w.at.Offset {
		w.at.Offset = 0
	}
	if _, err := f.Seek(w.at.Offset, io.SeekStart); err != nil {
		return err
	}
	in := bufio.NewReader(f)
	for ctx.Err() == nil {
		text, err := in.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		line(strings.TrimRight(text, "\r\n"))
		w.at.Offset += int64(len(text))
	}
	return nil
}

func openLog(path string) (*os.File, uint64, error) {
	f, err := os.Open(path) //nolint:gosec // the link's file
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, 0, errors.Join(err, f.Close())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return nil, 0, errors.Join(errors.New(path+" is not a file"), f.Close())
	}
	return f, st.Ino, nil
}
