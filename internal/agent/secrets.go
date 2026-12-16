package agent

import (
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// secrets are texts that must not leave this machine. A component may have
// printed one, or the service repeated one in an answer.
type secrets struct {
	mu   sync.Mutex
	list []string
}

// maxSecrets is enough for every token of the last days: lines that wait to be
// sent are looked at again before they go.
const maxSecrets = 200

// add makes a text a secret.
func (s *secrets) add(text string) {
	if len(text) < 6 {
		return // it would turn up by chance
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.list, text) {
		return
	}
	// The new list does not share memory with the old, which hide may be using.
	s.list = append(slices.Clone(s.list[max(0, len(s.list)+1-maxSecrets):]), text)
}

// hide replaces every secret in a text.
func (s *secrets) hide(text string) string {
	s.mu.Lock()
	list := s.list
	s.mu.Unlock()
	for _, secret := range list {
		text = strings.ReplaceAll(text, secret, "[removed]")
	}
	return text
}

// cut shortens a text to at most n bytes of whole characters.
func cut(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}
