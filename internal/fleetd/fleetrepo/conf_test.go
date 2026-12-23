package fleetrepo

import (
	"crypto/mldsa"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/release"
)

func TestConfProfiles(t *testing.T) {
	pub, key := newKey(t)
	for text, want := range map[string]Profile{
		"FLEET_RELEASE = sample/1\nFLEET_DESCRIPTION = for the lab\nsite = here\nSETTABLE_ATTRS_OWNER = slots\n": {
			Release: "sample/1", Description: "for the lab", Values: map[string]string{"site": "here"}, OwnerMaySet: []string{"slots"}},
		"# a comment\n\n  fleet_release\t=\tsample/1  \nSITE = here\nSlots = 2 * 2\n": {
			Release: "sample/1", Values: map[string]string{"site": "here", "slots": "4"}},
		"FLEET_RELEASE = sample/1\nsite = here\nslots = 2 * $(MINUTE) / 60\n": {
			Release: "sample/1", Values: map[string]string{"site": "here", "slots": "2"}},
		"FLEET_RELEASE = sample/1\nsite = here\nSETTABLE_ATTRS_OWNER = s*\n": {
			Release: "sample/1", Values: map[string]string{"site": "here"}, OwnerMaySet: []string{"site", "slots"}},
		"FLEET_RELEASE = sample/1\nSETTABLE_ATTRS_OWNER = SITE, slots site\n": {
			Release: "sample/1", OwnerMaySet: []string{"site", "slots"}},
	} {
		files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.conf": []byte(text)}
		s, err := Parse("c", files, []*mldsa.PublicKey{pub})
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		want.File = "profiles/p.conf"
		if got := s.Profiles["p"]; !reflect.DeepEqual(*got, want) {
			t.Errorf("%q:\n got %+v\nwant %+v", text, *got, want)
		}
	}
}

func TestConfProfileRefusals(t *testing.T) {
	pub, key := newKey(t)
	const head = "FLEET_RELEASE = sample/1\n"
	for name, tc := range map[string]struct{ text, want string }{
		"include":          {head + "include : /etc/passwd\n", "include is not allowed"},
		"include command":  {head + "include command : /bin/true\n", "include is not allowed"},
		"if":               {head + "if true\nsite = a\nendif\n", "if is not allowed"},
		"use":              {head + "use ROLE : Execute\n", "use is not allowed"},
		"a directive name": {head + "if = 1\n", "HTCondor's word"},
		"environment":      {head + "site = $ENV(HOME)\n", "'$' is allowed only"},
		"a function":       {head + "slots = $INT(2)\n", "'$' is allowed only"},
		"another macro":    {head + "site = $(FULL_HOSTNAME)\n", "$(FULL_HOSTNAME)"},
		"a default":        {head + "site = $(site:x)\n", "'$' is allowed only"},
		"continued":        {head + "site = a \\\n", "would continue it"},
		"carriage return":  {head + "site = a\r\n", "control characters"},
		"nul":              {head + "site = a\x00\n", "control characters"},
		"not utf-8":        {head + "site = \xff\n", "not UTF-8"},
		"subsystem":        {head + "STARTD.site = a\n", "want NAME = value"},
		"colon":            {head + "site := a\n", "want NAME = value"},
		"nothing":          {head + "=\n", "want NAME = value"},
		"twice":            {head + "site = a\nSITE = b\n", "also set on line 2"},
		"release twice":    {head + "fleet_release = sample/1\n", "also set on line 1"},
		"self":             {head + "site = $(site)x\n", "only an expression may refer to itself"},
		"no release":       {"site = a\n", "FLEET_RELEASE is required"},
		"unknown release":  {"FLEET_RELEASE = sample/9\nsite = a\n", `release "sample/9" is not in this commit`},
		"release refers":   {"FLEET_RELEASE = sample/$(MINUTE)\nsite = a\n", "may not refer to anything"},
		"undeclared":       {head + "site = a\nx = 1\n", "does not declare x"},
		"too many":         {head + "site = a\nslots = 9\n", "slots"},
		"not a number":     {head + "site = a\nslots = two\n", `"two" is not an integer`},
		"a fraction":       {head + "site = a\nslots = 1.5\n", "not an integer"},
		"bad string":       {head + "site = a b\n", "does not match"},
		"missing":          {head, "site: needs a value"},
		"owner unknown":    {head + "site = a\nSETTABLE_ATTRS_OWNER = x*\n", `"x*" matches no variable`},
		"owner pattern":    {head + "site = a\nSETTABLE_ATTRS_OWNER = s?te\n", "matches no variable"},
		"owner refers":     {head + "site = a\nSETTABLE_ATTRS_OWNER = $(MINUTE)\n", "may not refer"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.conf": []byte(tc.text)}
			_, err := Parse("c", files, []*mldsa.PublicKey{pub})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "profiles/p.conf") {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// A name that HTCondor would read as either of two variables is refused.
func TestConfAmbiguousName(t *testing.T) {
	r := testRelease("1")
	r.Variables["SITE"] = release.Variable{Type: "string", Default: ptr("x")}
	if _, _, ok := r.Lookup("site"); ok {
		t.Fatal("site is found though SITE is a variable too")
	}
	if n, _, ok := r.Lookup("SLOTS"); !ok || n != "slots" {
		t.Fatalf("%q %v", n, ok)
	}
}

func TestBothForms(t *testing.T) {
	pub, key := newKey(t)
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"profile": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n", "profiles/p.json": goodProfile},
			"keep one of the two"},
		"a bad profile": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample/9\n", "profiles/p.json": goodProfile},
			"keep one of the two"},
		"fleet": {map[string]string{"fleet.conf": "", "fleet.json": "{}"}, "fleet.json is there as well"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{"releases/a.json": signed(t, key, "1")}
			for k, v := range tc.files {
				files[k] = []byte(v)
			}
			_, err := Parse("c", files, []*mldsa.PublicKey{pub})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
		})
	}
}

func TestFleetConf(t *testing.T) {
	pub, key := newKey(t)
	day := config.Duration(24 * time.Hour)
	for text, want := range map[string]Fleet{
		"":                           {Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
		"# nothing\n":                {Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_OFFER = false": {Updates: Updates{Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_OFFER = FALSE": {Updates: Updates{Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_PROFILES = p":  {Updates: Updates{Offer: true, OnlyProfiles: []string{"p"}, Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_SPREAD = 2h\nFLEET_UPDATE_STOP_AFTER = 3 * 3\n": {
			Updates: Updates{Offer: true, Spread: config.Duration(2 * time.Hour), StopAfter: 9}},
		"FLEET_UPDATE_SPREAD = 1h30m\n": {Updates: Updates{Offer: true, Spread: config.Duration(90 * time.Minute), StopAfter: 3}},
		"fleet_default_profile = p\n":   {DefaultProfile: "p", Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
	} {
		files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.json": []byte(goodProfile),
			"fleet.conf": []byte(text)}
		s, err := Parse("c", files, []*mldsa.PublicKey{pub})
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		want.File, want.conf = "fleet.conf", true
		if !reflect.DeepEqual(s.Fleet, want) {
			t.Errorf("%q:\n got %+v\nwant %+v", text, s.Fleet, want)
		}
	}
	for text, want := range map[string]string{
		"FLEET_UPDATE_SPREAD = 7200":         "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 2 * $(HOUR)":  "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 2H":           "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 1d":           "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 1m":           "FLEET_UPDATE_SPREAD must be between",
		"FLEET_UPDATE_SPREAD = 721h":         "FLEET_UPDATE_SPREAD must be between",
		"FLEET_UPDATE_PROFILES =":            "FLEET_UPDATE_PROFILES is empty",
		"FLEET_UPDATE_PROFILES = q":          `FLEET_UPDATE_PROFILES names "q"`,
		"FLEET_UPDATE_STOP_AFTER = 0":        "FLEET_UPDATE_STOP_AFTER must be at least 1",
		"FLEET_UPDATE_STOP_AFTER = many":     "FLEET_UPDATE_STOP_AFTER",
		"FLEET_UPDATE_STOP_AFTER = 1 << 40":  "FLEET_UPDATE_STOP_AFTER",
		"FLEET_UPDATE_OFFER = maybe":         "FLEET_UPDATE_OFFER",
		"FLEET_UPDATE_OFFRE = false":         "FLEET_UPDATE_OFFRE is not a setting of fleet.conf",
		"FLEET_DEFAULT_PROFILE = nope":       `FLEET_DEFAULT_PROFILE names "nope"`,
		"FLEET_DEFAULT_PROFILE = $(MINUTE)p": `FLEET_DEFAULT_PROFILE names "60p"`,
		"include : other.conf":               "include is not allowed",
	} {
		files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.json": []byte(goodProfile),
			"fleet.conf": []byte(text + "\n")}
		_, err := Parse("c", files, []*mldsa.PublicKey{pub})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "fleet.conf") {
			t.Errorf("%q: err = %v, want one with %q", text, err, want)
		}
	}
}

func TestFleetConfWindows(t *testing.T) {
	pub, key := newKey(t)
	w := testRelease("w")
	w.Host = release.HostWSL
	e, err := release.Sign(w, key)
	if err != nil {
		t.Fatal(err)
	}
	signedW, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"w":    "",
		"p":    `FLEET_DEFAULT_PROFILE_WSL names "p", whose release sample/1 is not for Windows PCs`,
		"nope": `FLEET_DEFAULT_PROFILE_WSL names "nope"`,
	} {
		s, err := Parse("c", map[string][]byte{"releases/a.json": signed(t, key, "1"), "releases/w.json": signedW,
			"profiles/p.json": []byte(goodProfile), "profiles/w.conf": []byte("FLEET_RELEASE = sample/w\nsite = a\n"),
			"fleet.conf": []byte("FLEET_DEFAULT_PROFILE = p\nFLEET_DEFAULT_PROFILE_WSL = " + value + "\n")}, []*mldsa.PublicKey{pub})
		switch {
		case want != "":
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want one with %q", value, err, want)
			}
		case err != nil:
			t.Errorf("%s: %v", value, err)
		case s.Fleet.DefaultProfileWSL != value || s.Fleet.DefaultProfile != "p":
			t.Errorf("%s: %+v", value, s.Fleet)
		}
	}
}

func TestFleetConfMac(t *testing.T) {
	pub, key := newKey(t)
	m := &release.Release{
		Format: release.Format, Name: "sample", Version: "m", Platform: "darwin/arm64",
		Variables:  map[string]release.Variable{"site": {Type: "string"}},
		Components: []release.Component{{Name: "main", Kind: release.KindProcess, Program: "/opt/x/bin/x", Env: map[string]string{"SITE": "{{site}}"}}},
	}
	e, err := release.Sign(m, key)
	if err != nil {
		t.Fatal(err)
	}
	signedM, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"m":    "",
		"p":    `FLEET_DEFAULT_PROFILE_MAC names "p", whose release sample/1 is not for Macs`,
		"nope": `FLEET_DEFAULT_PROFILE_MAC names "nope"`,
	} {
		s, err := Parse("c", map[string][]byte{"releases/a.json": signed(t, key, "1"), "releases/m.json": signedM,
			"profiles/p.json": []byte(goodProfile), "profiles/m.conf": []byte("FLEET_RELEASE = sample/m\nsite = a\n"),
			"fleet.conf": []byte("FLEET_DEFAULT_PROFILE = p\nFLEET_DEFAULT_PROFILE_MAC = " + value + "\n")}, []*mldsa.PublicKey{pub})
		switch {
		case want != "":
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want one with %q", value, err, want)
			}
		case err != nil:
			t.Errorf("%s: %v", value, err)
		case s.Fleet.DefaultProfileMac != value || s.Fleet.DefaultProfile != "p":
			t.Errorf("%s: %+v", value, s.Fleet)
		}
	}
}

// git hands .conf files under profiles/ and fleet.conf to Parse, and no
// other .conf files.
func TestReadsConfFiles(t *testing.T) {
	pub, key := newKey(t)
	w := newWork(t)
	w.write("releases/a.json", signed(t, key, "1"))
	w.write("releases/x.conf", []byte("not read"))
	w.write("profiles/default.conf", []byte("FLEET_RELEASE = sample/1\nsite = here\n"))
	w.write("fleet.conf", []byte("FLEET_DEFAULT_PROFILE = default\n"))
	w.write("other.conf", []byte("not read"))
	w.commit()
	commit, files, err := w.repo().Files(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("files: %v", len(files))
	}
	s, err := Parse(commit, files, []*mldsa.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if s.Profiles["default"].Values["site"] != "here" || s.Fleet.DefaultProfile != "default" || s.Fleet.File != "fleet.conf" {
		t.Fatalf("%+v", s)
	}
}

func TestNormalizeValue(t *testing.T) {
	r := testRelease("1")
	r.Variables["start"] = release.Variable{Type: release.TypeExpr}
	r.Variables["on"] = release.Variable{Type: "bool"}
	for _, tc := range []struct{ name, in, want, err string }{
		{"slots", " 2 * 3 ", "6", ""},
		{"slots", "$(HOUR) / 1800", "2", ""},
		{"slots", "x", "", "not an integer"},
		{"on", "TRUE", "true", ""},
		{"on", "yes", "", "not true or false"},
		{"site", "$(MINUTE)", "60", ""},
		{"site", "$(site)", "", "only an expression"},
		{"site", "$(OTHER)", "", "$(OTHER)"},
		{"site", "$ENV(X)", "", "'$'"},
		{"start", "$(START) && (TARGET.WantX =?= true)", "$(start) && (TARGET.WantX =?= true)", ""},
		{"start", "$(start) || $(Start)", "$(start) || $(start)", ""},
		{"start", "$(MINUTE) > 1", "$(MINUTE) > 1", ""},
	} {
		got, err := NormalizeValue(tc.name, r.Variables[tc.name], tc.in)
		if got != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s = %q: %q %v", tc.name, tc.in, got, err)
		}
	}
}

// Lending hours that cannot be read are refused, saying what is wrong.
func TestLendingHoursProblems(t *testing.T) {
	empty := ""
	r := &release.Release{Format: release.FormatConf, Variables: map[string]release.Variable{
		"HTC_EP_LENDING_HOURS": {Type: "string", Pattern: "[A-Za-z0-9 :,-]*", Default: &empty},
	}}
	for value, want := range map[string]string{
		"Mon-Fri 18:00-08:00, Sat-Sun": "",
		"":                             "",
		"Mon-Fry":                      `HTC_EP_LENDING_HOURS: "Fry" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun`,
		"Mon 18:00":                    `HTC_EP_LENDING_HOURS: cannot read "Mon 18:00"`,
		"Mon;":                         "does not match",
	} {
		got := ""
		for _, p := range Problems(r, map[string]string{"HTC_EP_LENDING_HOURS": value}) {
			got += p.Error()
		}
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", value, got, want)
		}
	}
	// In a release of format 1, the variable is the release's own.
	r.Format = 1
	if p := Problems(r, map[string]string{"HTC_EP_LENDING_HOURS": "Mon-Fry"}); len(p) != 0 {
		t.Errorf("format 1: %v", p)
	}
}
