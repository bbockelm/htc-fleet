package wsl

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Distribution is the name of the WSL distribution, and of the Windows
// account that owns it.
const Distribution = "htc-fleet"

// LinkProgram is the link's path in the distribution.
const LinkProgram = "/usr/lib/htc-wsl/htc-wsl-link"

// generated starts each file that htc-wsl writes.
const generated = "# Written by htc-wsl from its settings each time it starts the distribution. Do not edit.\n"

// DistroConf is the distribution's /etc/wsl.conf. Nothing in it is a setting.
func DistroConf() string {
	return generated + `[boot]
systemd=true
[automount]
enabled=false
mountFsTab=false
[interop]
enabled=false
appendWindowsPath=false
[gpu]
enabled=false
[user]
default=root
`
}

// VMConfig is .wslconfig in htc-fleet's profile. totalMB is the PC's
// memory, for the default of half of it.
func VMConfig(s *Settings, totalMB int) string {
	memory := s.MemoryMB
	if memory == 0 {
		memory = max(totalMB/2, 1024)
	}
	var b strings.Builder
	b.WriteString(generated)
	b.WriteString("[wsl2]\n")
	fmt.Fprintf(&b, "memory=%dMB\n", memory)
	if s.Processors > 0 {
		fmt.Fprintf(&b, "processors=%d\n", s.Processors)
	}
	fmt.Fprintf(&b, "swap=%dMB\n", s.SwapMB)
	fmt.Fprintf(&b, "defaultVhdSize=%dGB\n", s.DiskGB)
	fmt.Fprintf(&b, "vmIdleTimeout=%d\n", s.VMIdleTimeout)
	b.WriteString("networkingMode=nat\nlocalhostForwarding=false\nguiApplications=false\nnestedVirtualization=false\ngpuSupport=false\n")
	b.WriteString("[general]\n")
	fmt.Fprintf(&b, "instanceIdleTimeout=%d\n", s.InstanceIdleTimeout)
	b.WriteString("[experimental]\n")
	fmt.Fprintf(&b, "autoMemoryReclaim=%s\n", s.MemoryReclaim)
	return b.String()
}

// ZygotePrefix starts the names of the files that htc-wsl writes into the
// distribution's /etc/htc-zygote/config.d. The link removes those of them
// that Windows no longer has.
const ZygotePrefix = "20-windows-"

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// ZygoteFiles are the configuration files, under the names they get in the
// distribution, in the order htc-zygote reads them. The first file comes
// first; those of the directory keep their order.
func ZygoteFiles(p Places, files []string) ([][2]string, error) {
	var out [][2]string
	for _, path := range files {
		data, err := os.ReadFile(path) //nolint:gosec // a file of the configuration, checked when read
		if err != nil {
			return nil, err
		}
		name := ZygotePrefix + "10-" + unsafeName.ReplaceAllString(filepath.Base(path), "_")
		if path == p.Conf {
			name = ZygotePrefix + "00-" + unsafeName.ReplaceAllString(filepath.Base(path), "_")
		}
		if !strings.HasSuffix(name, ".conf") {
			name += ".conf"
		}
		header := fmt.Sprintf("# Copied by htc-wsl from %s. Change it there.\n", path)
		out = append(out, [2]string{name, header + strings.ReplaceAll(string(data), "\r\n", "\n")})
	}
	return out, nil
}

// FilesReport carries wsl.conf and htc-zygote's files from Windows into the
// distribution. Each file's text is in base64.
func FilesReport(wslConf string, zygote [][2]string) *Report {
	r := NewReport(KindFiles).Set("WslConf", base64.StdEncoding.EncodeToString([]byte(wslConf)))
	for i, f := range zygote {
		r.Set(fmt.Sprintf("Zygote%dName", i), f[0])
		r.Set(fmt.Sprintf("Zygote%dText", i), base64.StdEncoding.EncodeToString([]byte(f[1])))
	}
	return r
}

// zygoteNameRE is a name that FilesReport may give a file in config.d.
var zygoteNameRE = regexp.MustCompile(`^` + ZygotePrefix + `[A-Za-z0-9._-]{1,120}\.conf$`)

// ParseFiles reads a report of FilesReport, and refuses a name of a file
// that is not one of htc-wsl's.
func ParseFiles(r *Report) (wslConf string, zygote [][2]string, err error) {
	text := func(name string) (string, error) {
		v, ok := r.Get(name)
		if !ok {
			return "", fmt.Errorf("no %s", name)
		}
		data, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		return string(data), nil
	}
	if wslConf, err = text("WslConf"); err != nil {
		return "", nil, err
	}
	for i := 0; ; i++ {
		name, ok := r.Get(fmt.Sprintf("Zygote%dName", i))
		if !ok {
			return wslConf, zygote, nil
		}
		if !zygoteNameRE.MatchString(name) {
			return "", nil, fmt.Errorf("%q is not a name of htc-wsl's files", name)
		}
		t, err := text(fmt.Sprintf("Zygote%dText", i))
		if err != nil {
			return "", nil, err
		}
		zygote = append(zygote, [2]string{name, t})
	}
}
