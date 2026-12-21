package server

import (
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/policy"
	"github.com/bbockelm/htc-fleet/release"
)

// What a host says is shown to people, so it is cut to size and stripped of
// characters that could disguise the text around it.

const (
	maxComponents = 64
	maxField      = 200
	maxMessage    = 2000
)

// cleanText removes control and formatting characters, such as those that
// change the direction of text, joins lines with semicolons, and limits the
// length.
func cleanText(s string, limit int) string {
	if strings.Contains(s, "\n") {
		lines := strings.Split(s, "\n")
		for i := range lines {
			lines[i] = strings.TrimSpace(lines[i])
		}
		s = strings.Join(slices.DeleteFunc(lines, func(l string) bool { return l == "" }), "; ")
		s = strings.ReplaceAll(s, ":; ", ": ")
	}
	s = strings.Map(func(c rune) rune {
		switch {
		case c == '\t' || c == '\r':
			return ' '
		case c == utf8.RuneError || unicode.In(c, unicode.C, unicode.Zl, unicode.Zp):
			return -1
		}
		return c
	}, s)
	return truncate(strings.TrimSpace(s), limit)
}

// truncate cuts s to at most n bytes without splitting a character.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func cleanMachine(m api.Machine) api.Machine {
	for _, f := range []*string{&m.Hostname, &m.Product, &m.Serial, &m.Platform, &m.Arch, &m.OS, &m.GPU, &m.Zygote} {
		*f = cleanText(*f, maxField)
	}
	m.CPUs, m.MemoryMB = max(m.CPUs, 0), max(m.MemoryMB, 0)
	if m.Host != release.HostWSL {
		m.Host, m.WindowsBuild, m.ReportingKey = "", "", ""
		return m
	}
	m.WindowsBuild = cleanText(m.WindowsBuild, maxField)
	if pub, err := release.ParsePublicKey(m.ReportingKey); err == nil {
		m.ReportingKey = release.FormatPublicKey(pub)
	} else {
		m.ReportingKey = ""
	}
	return m
}

func cleanStatus(s *api.Status) {
	s.Machine = cleanMachine(s.Machine)
	s.Generation = cleanText(s.Generation, maxField)
	s.ReleaseDigest = cleanText(s.ReleaseDigest, maxField)
	s.Refused = cleanText(s.Refused, maxMessage)
	s.UpdateError = cleanText(s.UpdateError, maxMessage)
	s.UpdateDigest = cleanText(s.UpdateDigest, maxField)
	s.DockerProblem = cleanText(s.DockerProblem, maxMessage)
	s.SendProblem = cleanText(s.SendProblem, maxMessage)
	s.IsolationProblem = cleanText(s.IsolationProblem, maxMessage)
	s.InstallProblem = cleanText(s.InstallProblem, maxMessage)
	if s.Updated != nil {
		s.Updated.Version = cleanText(s.Updated.Version, maxField)
	}
	s.AuditWaiting, s.LogsWaiting = max(s.AuditWaiting, 0), max(s.LogsWaiting, 0)
	switch s.SelfUpdate {
	case api.SelfUpdateOn, api.SelfUpdatePackage, api.SelfUpdatePackageOn, api.SelfUpdatePackageLocal, api.SelfUpdateOff:
	default:
		s.SelfUpdate = ""
	}
	for i := range s.Components {
		c := &s.Components[i]
		c.Name, c.Image, c.State = cleanText(c.Name, maxField), cleanText(c.Image, maxField), cleanText(c.State, 40)
		c.Program = cleanText(c.Program, maxField)
		c.Error = cleanText(c.Error, maxMessage)
	}
	s.Settings = cleanSettings(s.Settings)
	s.ReleaseFormats = cleanFormats(s.ReleaseFormats)
	s.ReleaseFeatures = cleanFeatures(s.ReleaseFeatures)
}

// Bounds of the release formats a host reads.
const (
	maxFormats = 16
	maxFormat  = 999
)

// cleanFormats are the release formats that make sense, each once, in order,
// and at most maxFormats of them.
func cleanFormats(in []int) []int {
	var seen [maxFormat + 1]bool
	for _, f := range in {
		if f >= 1 && f <= maxFormat {
			seen[f] = true
		}
	}
	var out []int
	for f := 1; f <= maxFormat && len(out) < maxFormats; f++ {
		if seen[f] {
			out = append(out, f)
		}
	}
	return out
}

// cleanFeatures are the features that this service knows, each once. No other
// is ever asked for.
func cleanFeatures(in []string) (out []string) {
	for _, f := range release.Features {
		if slices.Contains(in, f) {
			out = append(out, f)
		}
	}
	return out
}

// Bounds of what a host says about its settings.
const (
	maxOrigins      = 32
	maxAllowEntries = 128 // in each list of the policy
)

func cleanSettings(in *api.Settings) *api.Settings {
	if in == nil {
		return nil
	}
	out := &api.Settings{File: cleanText(in.File, maxField), AllowLacks: cleanText(in.AllowLacks, maxMessage), AllowLeftOut: in.AllowLeftOut}
	for _, name := range slices.Sorted(maps.Keys(in.Origins)) {
		if len(out.Origins) == maxOrigins {
			break
		}
		if out.Origins == nil {
			out.Origins = map[string]string{}
		}
		out.Origins[cleanText(name, 40)] = cleanText(in.Origins[name], maxField)
	}
	if in.Allow != nil && faithful(in.Allow) {
		out.Allow = in.Allow
	} else if in.Allow != nil {
		out.AllowLeftOut = true
	}
	return out
}

// faithful reports whether a policy can be kept and shown as it is: the
// service checks releases against it, so it is not kept at all if it would
// have to be cut or cleaned.
func faithful(p *policy.Policy) bool {
	lists := [][]string{p.Images, p.Capabilities, p.Devices, p.NetworkDrivers, p.Isolation.OpenNets}
	paths := make([]string, len(p.Binds))
	for i, b := range p.Binds {
		paths[i] = b.Path
	}
	lists = append(lists, paths)
	for _, l := range lists {
		if len(l) > maxAllowEntries {
			return false
		}
		for _, v := range l {
			if cleanText(v, maxField) != v {
				return false
			}
		}
	}
	return true
}
