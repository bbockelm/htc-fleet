package fleetrepo

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	condorconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/release"
)

// The repository's files may also be HTCondor configuration: fleet.conf and
// profiles/NAME.conf. They are a narrow part of the language: comments,
// blank lines and NAME = value, one to a line. A value may refer to
// $(MINUTE) and $(HOUR), and an expr variable's value to the variable
// itself, as in START = $(START) && (TARGET.WantX =?= true). Anything else,
// such as include, if, a continued line or a SUBSYS.NAME, is refused, and so
// is a name given twice.

// Names in a profile that are not the release's variables.
const (
	knobRelease     = "FLEET_RELEASE"
	knobDescription = "FLEET_DESCRIPTION"
	knobOwnerMaySet = "SETTABLE_ATTRS_OWNER"
)

// The settings of fleet.conf.
var (
	knobDefaultProfile = condorconfig.DefineString("FLEET_DEFAULT_PROFILE", "", condorconfig.Startup,
		"The profile of a new machine.")
	knobDefaultProfileWSL = condorconfig.DefineString("FLEET_DEFAULT_PROFILE_WSL", "", condorconfig.Startup,
		"The profile of a new Windows PC.")
	knobDefaultProfileMac = condorconfig.DefineString("FLEET_DEFAULT_PROFILE_MAC", "", condorconfig.Startup,
		"The profile of a new Mac.")
	knobUpdateOffer = condorconfig.DefineBool("FLEET_UPDATE_OFFER", true, condorconfig.Startup,
		"Offer machines newer builds of htc-zygote.")
	knobUpdateProfiles = condorconfig.DefineList("FLEET_UPDATE_PROFILES", nil, condorconfig.Startup,
		"Offer them only to machines with these profiles.")
	knobUpdateSpread = condorconfig.DefineDuration("FLEET_UPDATE_SPREAD", defaultSpread, condorconfig.Startup,
		"How long it takes to offer an update to every machine.")
	knobUpdateStopAfter = condorconfig.DefineInt("FLEET_UPDATE_STOP_AFTER", defaultStopAfter, condorconfig.Startup,
		"How many machines may fail to install an update before it is no longer offered.")
)

var fleetKnobs = []condorconfig.Knob{knobDefaultProfile.Knob, knobDefaultProfileWSL.Knob, knobDefaultProfileMac.Knob, knobUpdateOffer.Knob, knobUpdateProfiles.Knob,
	knobUpdateSpread.Knob, knobUpdateStopAfter.Knob}

// assignment is one line of a file.
type assignment struct {
	Name  string
	Value string // as written, without the spaces around it
	Line  int
	// Self is that the value refers to the name itself.
	Self bool
}

var (
	assignRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)[ \t]*=[ \t]*(.*?)[ \t]*$`)
	refRE    = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_]*)\)`)
	// directives are HTCondor's words that a line may start with.
	directives = []string{"include", "if", "elif", "else", "endif", "use", "error", "warning"}
)

// sentinel stands for a variable's earlier value while a file is read. No
// file may hold it: control characters are refused.
const sentinel = "\x01SELF\x01"

// scanConf reads the assignments of a file, refusing what is outside the
// narrow language.
func scanConf(data []byte) ([]assignment, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("the file is not UTF-8")
	}
	var out []assignment
	var errs []error
	seen := map[string]int{}
	for i, line := range strings.Split(string(data), "\n") {
		n := i + 1
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("line %d: %s", n, fmt.Sprintf(format, args...)))
		}
		if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			bad("control characters, such as a carriage return, are not allowed")
			continue
		}
		text := strings.TrimSpace(line)
		switch {
		case strings.HasSuffix(text, `\`):
			bad(`a line may not end in \, which would continue it`)
			continue
		case text == "" || strings.HasPrefix(text, "#"):
			continue
		}
		m := assignRE.FindStringSubmatch(text)
		if m == nil {
			words := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == '\t' || r == ':' || r == '=' })
			if len(words) > 0 && slices.Contains(directives, strings.ToLower(words[0])) {
				word := strings.ToLower(words[0])
				bad("%s is not allowed here; only NAME = value", word)
			} else {
				bad("want NAME = value, with a name of letters, digits and '_'")
			}
			continue
		}
		a := assignment{Name: m[1], Value: m[2], Line: n}
		if slices.Contains(directives, strings.ToLower(a.Name)) {
			bad("%s is HTCondor's word, not a name", a.Name)
			continue
		}
		if first, ok := seen[strings.ToUpper(a.Name)]; ok {
			bad("%s is also set on line %d; set each name once", a.Name, first)
			continue
		}
		seen[strings.ToUpper(a.Name)] = n
		if err := checkRefs(&a); err != nil {
			bad("%s: %v", a.Name, err)
			continue
		}
		out = append(out, a)
	}
	return out, errors.Join(errs...)
}

// checkRefs allows $(MINUTE), $(HOUR) and the name itself, and no other '$'.
// A reference to the name itself is written $(NAME) after, in the name's
// spelling.
func checkRefs(a *assignment) error {
	var bad error
	rest := refRE.ReplaceAllStringFunc(a.Value, func(m string) string {
		ref := m[2 : len(m)-1]
		switch {
		case strings.EqualFold(ref, "MINUTE") || strings.EqualFold(ref, "HOUR"):
		case strings.EqualFold(ref, a.Name):
			a.Self = true
		default:
			bad = fmt.Errorf("$(%s): a value may refer only to $(MINUTE), $(HOUR) and, for an expression, to %s itself", ref, a.Name)
		}
		return ""
	})
	if bad != nil {
		return bad
	}
	if strings.Contains(rest, "$") {
		return errors.New("'$' is allowed only in $(MINUTE), $(HOUR) and, for an expression, $(" + a.Name + ")")
	}
	if a.Self {
		a.Value = refRE.ReplaceAllStringFunc(a.Value, func(m string) string {
			if strings.EqualFold(m[2:len(m)-1], a.Name) {
				return "$(" + a.Name + ")"
			}
			return m
		})
	}
	return nil
}

// readConf reads a file as HTCondor does, with no access to anything but its
// text and the time constants, and checks that HTCondor reads each line as
// scanConf did. A name that refers to itself has the sentinel for its
// earlier value.
func readConf(name string, data []byte, lines []assignment) (*condorconfig.Config, error) {
	cc := condorconfig.NewEmptyWithOptions(condorconfig.ConfigOptions{SkipDefaults: true, TimeConstants: true,
		NoEnvOverrides: true, NoLocalAccess: true, HTCondorCompat: true})
	for _, a := range lines {
		if a.Self {
			cc.Set(a.Name, sentinel)
		}
	}
	if err := cc.ReadSource(name, strings.NewReader(string(data))); err != nil {
		return nil, err
	}
	assigned := cc.AssignedNames()
	var errs []error
	for _, a := range lines {
		raw, ok := cc.RawValue(a.Name)
		if !ok || strings.ReplaceAll(raw, sentinel, "$("+a.Name+")") != a.Value {
			errs = append(errs, fmt.Errorf("line %d: HTCondor reads %s as %q", a.Line, a.Name, raw))
		}
		delete(assigned, strings.ToUpper(a.Name))
	}
	for _, n := range slices.Sorted(maps.Keys(assigned)) {
		errs = append(errs, fmt.Errorf("HTCondor reads an assignment of %s that is not a line of its own", assigned[n]))
	}
	return cc, errors.Join(errs...)
}

// parseConfProfile reads profiles/NAME.conf.
func parseConfProfile(data []byte, releases map[string]*Release) (*Profile, *Release, error) {
	lines, err := scanConf(data)
	if err != nil {
		return nil, nil, err
	}
	cc, err := readConf("profile", data, lines)
	if err != nil {
		return nil, nil, err
	}
	p := &Profile{}
	var errs []error
	var owner string
	var vars []assignment
	for _, a := range lines {
		switch strings.ToUpper(a.Name) {
		case knobRelease:
			p.Release = a.Value
		case knobDescription:
			p.Description = a.Value
		case knobOwnerMaySet:
			owner = a.Value
		default:
			vars = append(vars, a)
			continue
		}
		if a.Self || strings.Contains(a.Value, "$") {
			errs = append(errs, fmt.Errorf("line %d: %s may not refer to anything", a.Line, a.Name))
		}
	}
	if p.Release == "" {
		return nil, nil, errors.Join(append(errs, errors.New(knobRelease+" is required: the release, as name/version"))...)
	}
	r := releases[p.Release]
	if r == nil {
		return nil, nil, errors.Join(append(errs, fmt.Errorf("%s: release %q is not in this commit", knobRelease, p.Release))...)
	}
	for _, a := range vars {
		name, v, ok := r.Lookup(a.Name)
		if !ok {
			errs = append(errs, fmt.Errorf("line %d: release %s does not declare %s", a.Line, p.Release, a.Name))
			continue
		}
		value, err := confValue(cc, a, v)
		if err != nil {
			errs = append(errs, fmt.Errorf("line %d: %s: %w", a.Line, a.Name, err))
			continue
		}
		if p.Values == nil {
			p.Values = map[string]string{}
		}
		p.Values[name] = value
	}
	if owner != "" {
		names, err := settable(r.Release, owner)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", knobOwnerMaySet, err))
		}
		p.OwnerMaySet = names
	}
	return p, r, errors.Join(errs...)
}

// confValue is a variable's value as it is sent: an int evaluated, as
// HTCondor's param_integer does, and a bool as true or false.
func confValue(cc *condorconfig.Config, a assignment, v release.Variable) (string, error) {
	if a.Self && v.Type != release.TypeExpr {
		return "", errors.New("only an expression may refer to itself")
	}
	value, _ := cc.Get(a.Name)
	return Normalize(v, value, a.Value)
}

// Normalize is a variable's value, written in HTCondor's syntax, as it is
// sent to machines: an int is evaluated (2 * 60, or 2 * $(MINUTE) as
// written, is 120), a bool is true or false in any case, and an expression
// is kept as written. expanded is the value with $(MINUTE) and $(HOUR)
// replaced; written is the value as written.
func Normalize(v release.Variable, expanded, written string) (string, error) {
	switch v.Type {
	case "int":
		n, err := condorconfig.ParseInteger(expanded)
		if err != nil {
			return "", fmt.Errorf("%q is not an integer", written)
		}
		return strconv.FormatInt(n, 10), nil
	case "bool":
		switch strings.ToLower(expanded) {
		case "true", "false":
			return strings.ToLower(expanded), nil
		}
		return "", fmt.Errorf("%q is not true or false", written)
	case release.TypeExpr:
		return written, nil
	}
	return expanded, nil
}

// NormalizeValue is Normalize for a value typed in by a person: $(MINUTE) and
// $(HOUR) are expanded, and, for an expression, $(NAME) of the variable
// itself is kept. Anything else that refers to a macro is refused.
func NormalizeValue(name string, v release.Variable, value string) (string, error) {
	value = strings.TrimSpace(value)
	a := assignment{Name: name, Value: value}
	if err := checkRefs(&a); err != nil {
		return "", err
	}
	if a.Self && v.Type != release.TypeExpr {
		return "", errors.New("only an expression may refer to itself")
	}
	expanded := refRE.ReplaceAllStringFunc(value, func(m string) string {
		switch strings.ToUpper(m[2 : len(m)-1]) {
		case "MINUTE":
			return "60"
		case "HOUR":
			return "3600"
		}
		return m
	})
	return Normalize(v, expanded, a.Value)
}

// settable reads SETTABLE_ATTRS_OWNER: names or patterns with '*', separated
// by commas or spaces, as HTCondor's SETTABLE_ATTRS lists are. Each must match
// a variable of r, and the result is those variables.
func settable(r *release.Release, list string) ([]string, error) {
	var out []string
	var errs []error
	for _, pattern := range condorconfig.SplitConfigList(list) {
		var matched []string
		for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
			if ok, _ := path.Match(strings.ToUpper(pattern), strings.ToUpper(name)); ok && strings.ContainsAny(pattern, "*") ||
				strings.EqualFold(pattern, name) {
				matched = append(matched, name)
			}
		}
		if strings.ContainsAny(pattern, "?[]\\") || len(matched) == 0 {
			errs = append(errs, fmt.Errorf("%q matches no variable of release %s %s", pattern, r.Name, r.Version))
			continue
		}
		for _, m := range matched {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out, errors.Join(errs...)
}

// parseConfFleet reads fleet.conf.
func parseConfFleet(data []byte) (Fleet, error) {
	f := defaultFleet()
	lines, err := scanConf(data)
	if err != nil {
		return f, err
	}
	cc, err := readConf("fleet.conf", data, lines)
	if err != nil {
		return f, err
	}
	var errs []error
	for _, a := range lines {
		if !slices.ContainsFunc(fleetKnobs, func(k condorconfig.Knob) bool { return strings.EqualFold(k.Name(), a.Name) }) {
			errs = append(errs, fmt.Errorf("line %d: %s is not a setting of fleet.conf", a.Line, a.Name))
		}
	}
	cc.SetKnobErrorHandler(func(k condorconfig.Knob, raw string, err error) {
		errs = append(errs, fmt.Errorf("%s = %s: %w", k.Name(), raw, err))
	})
	f.DefaultProfile, f.DefaultProfileWSL = knobDefaultProfile.Get(cc), knobDefaultProfileWSL.Get(cc)
	f.DefaultProfileMac = knobDefaultProfileMac.Get(cc)
	f.Updates.Offer = knobUpdateOffer.Get(cc)
	if v, ok := knobUpdateProfiles.Lookup(cc); ok {
		f.Updates.OnlyProfiles = v
	}
	if slices.ContainsFunc(lines, func(a assignment) bool {
		return strings.EqualFold(a.Name, knobUpdateProfiles.Name()) && len(condorconfig.SplitConfigList(a.Value)) == 0
	}) {
		// HTCondor reads an empty list as no setting; here it is refused,
		// as it could mean no machine.
		f.Updates.OnlyProfiles = []string{}
	}
	if raw, ok := cc.Get(knobUpdateSpread.Name()); ok {
		d, err := config.ParseDuration(strings.TrimSpace(raw))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s = %s: %w", knobUpdateSpread.Name(), raw, err))
		}
		f.Updates.Spread = config.Duration(d)
	}
	n := knobUpdateStopAfter.Get(cc)
	if n < -1<<31 || n > 1<<31-1 {
		errs = append(errs, fmt.Errorf("%s is too large", knobUpdateStopAfter.Name()))
	} else {
		f.Updates.StopAfter = int(n)
	}
	f.conf = true
	return f, errors.Join(errs...)
}
