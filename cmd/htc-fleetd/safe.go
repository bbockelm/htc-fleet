package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Machines say what they like, and a terminal acts on escape sequences: one
// can set the clipboard, or rewrite what is on the screen. What the commands
// print escapes them.

// escaped reports whether printable escapes r: control characters (C0, DEL
// and C1), formatting characters, such as those that change the direction of
// text, and the line and paragraph separators U+2028 and U+2029.
func escaped(r rune) bool { return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) }

// printable escapes the characters of s that escaped reports, as \xHH or
// \uHHHH, but those in keep, and each byte that is not UTF-8 as \xHH.
func printable(s, keep string) string {
	esc := func(r rune) bool { return escaped(r) && !strings.ContainsRune(keep, r) }
	if utf8.ValidString(s) && strings.IndexFunc(s, esc) < 0 {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case !esc(r):
			b.WriteString(s[i : i+n])
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
		i += n
	}
	return b.String()
}

// escapeJSON escapes what JSON may hold as it is but printable escapes. Such
// characters occur only within strings, where \u escapes mean the same.
func escapeJSON(s string) string {
	if strings.IndexFunc(s, escaped) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if escaped(r) && r != '\n' {
			fmt.Fprintf(&b, `\u%04x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// safeWriter writes whole lines, with printable's escapes but for newlines
// and tabs; raw writes them as they are.
type safeWriter struct {
	w    io.Writer
	raw  bool
	part []byte
}

// maxPart is the longest piece of a line that waits for its end.
const maxPart = 64 << 10

func (s *safeWriter) Write(p []byte) (int, error) {
	s.part = append(s.part, p...)
	end := bytes.LastIndexByte(s.part, '\n') + 1
	if end == 0 && len(s.part) < maxPart {
		return len(p), nil
	}
	if end == 0 {
		end = len(s.part)
	}
	err := s.write(s.part[:end])
	s.part = append(s.part[:0], s.part[end:]...)
	return len(p), err
}

func (s *safeWriter) write(b []byte) error {
	var err error
	if s.raw {
		_, err = s.w.Write(b)
	} else {
		_, err = io.WriteString(s.w, printable(string(b), "\n\t"))
	}
	return err
}

// Flush writes what is left.
func (s *safeWriter) Flush() error {
	err := s.write(s.part)
	s.part = s.part[:0]
	return err
}

// isTerminal reports whether w is a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
