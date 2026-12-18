package config

import (
	"encoding/json"
	"fmt"
)

// withRemoved is the file with the settings that are no longer read. A file
// that has them is still accepted, with a warning for each.
type withRemoved struct {
	Config
	Git struct {
		Git
		PollInterval json.RawMessage `json:"poll_interval"`
	} `json:"git"`
	Enrollment struct {
		Enrollment
		CodeLifetime json.RawMessage `json:"code_lifetime"`
		PerMinute    json.RawMessage `json:"per_minute"`
		MaxPerSource json.RawMessage `json:"max_per_source"`
		MaxTotal     json.RawMessage `json:"max_total"`
	} `json:"enrollment"`
	Audit struct {
		Audit
		JournalFileMB json.RawMessage `json:"journal_file_mb"`
		JournalFiles  json.RawMessage `json:"journal_files"`
	} `json:"audit"`
}

// config returns the settings that are read, with a warning about each
// removed one that the file has.
func (w *withRemoved) config() *Config {
	c := w.Config
	c.Git, c.Enrollment, c.Audit = w.Git.Git, w.Enrollment.Enrollment, w.Audit.Audit
	for _, name := range w.removed() {
		c.warnings = append(c.warnings, fmt.Sprintf("%s is no longer a setting and is ignored; remove it", name))
	}
	if c.DefaultProfile != "" {
		c.warnings = append(c.warnings, "default_profile has moved to FLEET_DEFAULT_PROFILE in the fleet repository's fleet.conf; "+
			"this file's value is used only while the repository sets none. Remove it here once fleet.conf has it")
	}
	return &c
}

// removed are the settings that the file has but are no longer read.
func (w *withRemoved) removed() []string {
	var out []string
	for _, r := range []struct {
		name  string
		given json.RawMessage
	}{
		{"git.poll_interval", w.Git.PollInterval},
		{"enrollment.code_lifetime", w.Enrollment.CodeLifetime},
		{"enrollment.per_minute", w.Enrollment.PerMinute},
		{"enrollment.max_per_source", w.Enrollment.MaxPerSource},
		{"enrollment.max_total", w.Enrollment.MaxTotal},
		{"audit.journal_file_mb", w.Audit.JournalFileMB},
		{"audit.journal_files", w.Audit.JournalFiles},
	} {
		if r.given != nil {
			out = append(out, r.name)
		}
	}
	return out
}
