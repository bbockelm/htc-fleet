package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetclient"
)

// The commands that read a service as a person, with a token that the person
// approves in the browser.

const toolUsage = `
Reading a service as yourself:
  htc-fleetd login URL                                 log in to the service at URL in your browser
  htc-fleetd logout [-service URL]                     forget the token
  htc-fleetd machines [-service URL] [-mine] [-json]   list the machines you may see
  htc-fleetd status [-service URL] [-json] MACHINE     show a machine: its state, what it reports, its history
  htc-fleetd logs [-service URL] [-tail N] [-since T] [-all] [-json] [-raw] MACHINE COMPONENT
                                                       show the last lines of a component's log; T is a
                                                       duration such as 2h, or a time in RFC 3339 form

MACHINE is a machine's id, or its name or hostname. URL is https, or http to
this machine. Control characters that a machine sends are printed escaped;
-raw prints log lines as sent, to a file or a pipe. Tokens are kept in
htc-fleet/logins.json in your configuration directory, and last an hour.
`

// tool is what the commands share.
type tool struct {
	out     io.Writer
	errOut  io.Writer
	file    string // of the logins; "" for the default
	http    *http.Client
	service *string
	json    *bool
	wait    func(ctx context.Context, d time.Duration) error // between polls; nil for a timer
}

func newTool() *tool {
	return &tool{out: os.Stdout, errOut: os.Stderr, http: &http.Client{Timeout: time.Minute}}
}

func (t *tool) flags(fs *flag.FlagSet) {
	t.service = fs.String("service", "", "the service's `URL` (default the one logged in to last)")
	t.json = fs.Bool("json", false, "print JSON")
}

// parse parses flags that may come after the arguments too.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var out []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return out, nil
		}
		out = append(out, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (t *tool) logins() (*fleetclient.Logins, string, error) {
	file := t.file
	if file == "" {
		var err error
		if file, err = fleetclient.DefaultFile(); err != nil {
			return nil, "", err
		}
	}
	l, err := fleetclient.Load(file)
	return l, file, err
}

// run runs a command. What the service or a machine says may hold anything,
// so neither its output nor its errors carry control characters as they are.
func (t *tool) run(ctx context.Context, fs *flag.FlagSet, command string, args []string) error {
	err := t.command(ctx, fs, command, args)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return err
	}
	return errors.New(printable(err.Error(), ""))
}

func (t *tool) command(ctx context.Context, fs *flag.FlagSet, command string, args []string) error {
	switch command {
	case "login":
		return t.login(ctx, fs, args)
	case "logout":
		return t.logout(fs, args)
	}
	t.flags(fs)
	mine := fs.Bool("mine", false, "only your own machines")
	tail := fs.Int("tail", 0, "how many of the last `lines` (default 500, at most 5000)")
	since := fs.String("since", "", "only lines from `T` on: a duration such as 2h, or a time in RFC 3339 form")
	all := fs.Bool("all", false, "every line, as text")
	raw := fs.Bool("raw", false, "print log lines as the machine sent them, control characters and all; not to a terminal")
	args, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := takes(fs, command); err != nil {
		return err
	}
	if (*raw || *all) && *t.json {
		return errors.New("-all and -raw print text; they do not go with -json")
	}
	want := map[string]int{"machines": 0, "status": 1, "logs": 2}[command]
	if len(args) != want {
		return fmt.Errorf("%s wants %d arguments; see htc-fleetd help", command, want)
	}
	r, err := t.reader()
	if err != nil {
		return err
	}
	switch command {
	case "machines":
		list, err := r.Machines(ctx, *mine)
		if err != nil {
			return err
		}
		return t.print(list, func(w io.Writer) { printMachines(w, list) })
	case "status":
		m, err := r.Find(ctx, args[0])
		if err != nil {
			return err
		}
		return t.print(m, func(w io.Writer) { printMachine(w, m) })
	}
	q := fleetclient.LogQuery{Source: args[1], Tail: *tail}
	if q.Since, err = sinceTime(*since, time.Now()); err != nil {
		return err
	}
	m, err := r.Find(ctx, args[0])
	if err != nil {
		return err
	}
	if !hasLog(m, q.Source) {
		return fmt.Errorf("%s has no log of %q; it has: %s", m.Label, q.Source, logNames(m))
	}
	out := t.safe()
	if *raw {
		if isTerminal(t.out) {
			return errors.New("-raw prints what a terminal could act on; send it to a file or a pipe")
		}
		out = &safeWriter{w: t.out, raw: true}
	}
	if *all {
		return errors.Join(r.Download(ctx, m.ID, q, out), out.Flush())
	}
	p, err := r.Logs(ctx, m.ID, q)
	if err != nil {
		return err
	}
	if *t.json {
		return t.print(p, nil)
	}
	printLog(out, p)
	return out.Flush()
}

// takes refuses the flags that are set but that command does not use.
func takes(fs *flag.FlagSet, command string) error {
	uses := map[string][]string{
		"machines": {"service", "json", "mine"},
		"status":   {"service", "json"},
		"logs":     {"service", "json", "tail", "since", "all", "raw"},
	}[command]
	var stray []string
	fs.Visit(func(f *flag.Flag) {
		if !slices.Contains(uses, f.Name) {
			stray = append(stray, "-"+f.Name)
		}
	})
	if len(stray) > 0 {
		return fmt.Errorf("%s does not take %s", command, strings.Join(stray, " or "))
	}
	return nil
}

func (t *tool) reader() (*fleetclient.Reader, error) {
	all, _, err := t.logins()
	if err != nil {
		return nil, err
	}
	l, err := all.For(*t.service)
	if err != nil {
		return nil, err
	}
	if !l.Live(time.Now()) {
		return nil, fmt.Errorf("your login to %s expired at %s; run: htc-fleetd login %s", l.Service, l.Expires.Local().Format(time.Kitchen), l.Service)
	}
	return &fleetclient.Reader{HTTP: t.http, Login: l}, nil
}

// print prints v as JSON with -json, and otherwise as text. JSON escapes
// every control character, as \u escapes that decode to the same text.
func (t *tool) print(v any, text func(io.Writer)) error {
	if *t.json {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		_, err = io.WriteString(t.out, escapeJSON(string(data))+"\n")
		return err
	}
	out := t.safe()
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	text(w)
	return errors.Join(w.Flush(), out.Flush())
}

// safe is the output for text: control characters escaped.
func (t *tool) safe() *safeWriter { return &safeWriter{w: t.out} }

func (t *tool) login(ctx context.Context, fs *flag.FlagSet, args []string) error {
	args, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return errors.New("want the service's URL, such as https://fleet.example.org")
	}
	all, file, err := t.logins()
	if err != nil {
		return err
	}
	d := &fleetclient.Device{HTTP: t.http, Wait: t.wait}
	l, err := d.LogIn(ctx, args[0], func(p fleetclient.Prompt) {
		_, _ = fmt.Fprintf(t.errOut, "To let this tool read machines as you, open\n\n  %s\n\nand check that it shows the code %s. Waiting until %s.\n",
			printable(p.URL, ""), printable(p.Code, ""), p.Expires.Local().Format(time.Kitchen))
	})
	if err != nil {
		return err
	}
	all.Current = l.Service
	all.Logins[l.Service] = l
	if err := all.Save(file); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(t.errOut, "Logged in to %s until %s.\n", l.Service, l.Expires.Local().Format(time.Kitchen))
	return nil
}

func (t *tool) logout(fs *flag.FlagSet, args []string) error {
	service := fs.String("service", "", "the service's `URL` (default the one logged in to last)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	all, file, err := t.logins()
	if err != nil {
		return err
	}
	l, err := all.For(*service)
	if err != nil {
		return err
	}
	delete(all.Logins, l.Service)
	if all.Current == l.Service {
		all.Current = ""
	}
	return all.Save(file)
}

// sinceTime reads -since.
func sinceTime(s string, now time.Time) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return now.Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("-since %q is neither a duration such as 2h nor a time such as 2026-01-02T15:04:05Z", s)
	}
	return t, nil
}

func hasLog(m *api.MachineDetail, name string) bool {
	for _, l := range m.Logs {
		if l.Name == name {
			return true
		}
	}
	return false
}

func logNames(m *api.MachineDetail) string {
	if len(m.Logs) == 0 {
		return "none"
	}
	names := make([]string, len(m.Logs))
	for i, l := range m.Logs {
		names[i] = l.Name
	}
	return strings.Join(names, ", ")
}

func ago(t *time.Time) string {
	if t == nil {
		return "never"
	}
	d := time.Since(*t)
	switch {
	case d < time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm ago", int(d.Hours()), int(d.Minutes())%60)
	}
	return t.Local().Format("2006-01-02 15:04")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func printMachines(w io.Writer, list []api.MachineSummary) {
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	say("ID\tNAME\tOWNER\tSTATE\tPROFILE\tRUNNING\tSEEN\n")
	for _, m := range list {
		say("%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.Label, m.Owner, m.State.Key, orDash(m.Profile), orDash(m.Running), ago(m.SeenAt))
	}
}

// printSettings prints where the machine's settings come from.
func printSettings(w io.Writer, m *api.MachineDetail) {
	if len(m.Settings) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "\nSETTING\tFROM")
	for _, o := range m.Settings {
		_, _ = fmt.Fprintf(w, "%s\t%s\n", o.Name, o.From)
	}
}

func printMachine(w io.Writer, m *api.MachineDetail) {
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	line := func(k, v string) {
		if v != "" {
			say("%s:\t%s\n", k, v)
		}
	}
	line("Machine", m.Label+" ("+m.ID+")")
	line("Owner", m.Owner+" ("+m.OwnerPrincipal+")")
	line("State", m.State.Text)
	line("Hostname", m.Hostname)
	desc := []string{}
	for _, s := range []string{m.Machine.Product, m.Machine.OS, m.Machine.Arch, m.Machine.GPU} {
		if s != "" {
			desc = append(desc, s)
		}
	}
	if m.Machine.CPUs > 0 {
		desc = append(desc, fmt.Sprintf("%d CPUs, %d MB", m.Machine.CPUs, m.Machine.MemoryMB))
	}
	line("Hardware", strings.Join(desc, "; "))
	line("htc-zygote", m.Machine.Zygote)
	line("Profile", orDash(m.Profile))
	line("Should run", m.Release)
	line("Runs", m.Running)
	line("Last seen", ago(m.SeenAt))
	line("Last report", ago(m.ReportedAt))
	if m.Paused {
		line("Paused", "by the owner")
	}
	if m.Suspended {
		line("Suspended", "by staff")
	}
	if m.RevokedAt != nil {
		line("Revoked", m.RevokedAt.Local().Format(time.RFC3339))
	}
	line("Held", m.Held)
	line("Docker problem", m.DockerProblem)
	line("Sending problem", m.SendProblem)
	line("Isolation problem", m.IsolationProblem)
	if m.ClockOff != 0 {
		line("Clock", fmt.Sprintf("off by %ds", m.ClockOff))
	}
	if m.SendsLogs != nil && !*m.SendsLogs {
		line("Logs", "the owner turned off sending them")
	}
	line("Key", m.Key)
	line("Allow lacks", m.AllowLacks)
	printSettings(w, m)
	if len(m.Components) > 0 {
		say("\nCOMPONENT\tSTATE\tSINCE\tRUNS\tERROR\n")
		for _, c := range m.Components {
			since := c.Since
			say("%s\t%s\t%s\t%s\t%s\n", c.Name, c.State, ago(&since), orDash(c.Image+c.Program), c.Error)
		}
	}
	if len(m.Logs) > 0 {
		say("\nLOG\tBYTES\tLAST LINE\n")
		for _, l := range m.Logs {
			say("%s\t%d\t%s\n", l.Name, l.Bytes, ago(l.Last))
		}
	}
	if len(m.Events) > 0 {
		say("\nHISTORY, NEWEST FIRST\n")
		for _, e := range m.Events {
			say("%s\t%s\n", e.At.Local().Format("2006-01-02 15:04:05"), e.Text)
		}
	}
}

func printLog(w io.Writer, p *api.LogPage) {
	for _, l := range p.Lines {
		text := l.Text
		switch {
		case l.Restarted:
			text = "--- the machine started anew; lines may be missing here ---"
		case l.Missing == 1:
			text = "--- 1 line is missing here ---"
		case l.Missing > 0:
			text = fmt.Sprintf("--- %d lines are missing here ---", l.Missing)
		}
		_, _ = fmt.Fprintf(w, "%s %s\n", l.Time.UTC().Format("2006-01-02T15:04:05.000Z"), text)
	}
}
