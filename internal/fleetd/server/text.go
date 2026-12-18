package server

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/api"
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
	s.AuditWaiting, s.LogsWaiting = max(s.AuditWaiting, 0), max(s.LogsWaiting, 0)
	switch s.SelfUpdate {
	case api.SelfUpdateOn, api.SelfUpdatePackage, api.SelfUpdateOff:
	default:
		s.SelfUpdate = ""
	}
	for i := range s.Components {
		c := &s.Components[i]
		c.Name, c.Image, c.State = cleanText(c.Name, maxField), cleanText(c.Image, maxField), cleanText(c.State, 40)
		c.Error = cleanText(c.Error, maxMessage)
	}
}
