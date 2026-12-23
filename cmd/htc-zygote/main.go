// Command htc-zygote runs work for others on a machine, as its owner allows.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent"
	"github.com/htcondor/htc-fleet/internal/agent/dockerproxy"
	"github.com/htcondor/htc-fleet/internal/agent/isolatechild"
	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/internal/setup"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/version"
)

const usage = `Usage: sudo htc-zygote COMMAND

  status [-json]           What this machine is doing, and why
  pause                    Stop all work within about a minute, and take no more
  resume                   Take work again
  enroll                   Connect this machine to the service
  key                      Show this machine's public key, to register it by hand
  logs [-f] [COMPONENT]    Show the log of the agent, or of one component
  policy                   Show what this machine allows
  remove                   Stop everything and delete all that was installed

Used by the installer, packages, systemd and launchd:
  install -service URL -release-keys FILE    Set up and start the agent. FILE has a
                                             key on each line; "-" is standard input
  connect -service URL -for UID              Set up the agent for the service if it is
                                             not, and start an enrollment that user UID
                                             follows in the Mac app
  package-files DIR                          Write the files a package needs
  enrolled                                   Exit with status 0 if this machine is enrolled
  run                                        Be the agent
  stop-jobs                                  Stop what runs jobs, after the agent failed
  version
`

// runner is what runs the components.
var runner = map[bool]string{false: "Docker", true: "launchd"}[runtime.GOOS == "darwin"]

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "htc-zygote:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	var f flags
	fs.StringVar(&f.config, "config", agent.ConfigFile, "")
	fs.BoolVar(&f.json, "json", false, "")
	fs.BoolVar(&f.follow, "f", false, "")
	fs.BoolVar(&f.yes, "yes", false, "")
	fs.BoolVar(&f.keepSettings, "keep-settings", false, "")
	fs.StringVar(&f.service, "service", "", "")
	fs.StringVar(&f.keys, "release-keys", "", "")
	fs.IntVar(&f.forUID, "for", -1, "")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "version":
		fmt.Println(strings.TrimSpace(version.Version + " " + version.Commit))
		return nil
	case "isolate":
		// Not listed: the process that keeps the isolation, which the agent
		// starts. Standard output is the agent's; nothing else may write to it.
		out := os.Stdout
		os.Stdout = os.Stderr
		return agent.RunIsolation(ctx, os.Stdin, out)
	case "package-files":
		if fs.NArg() != 1 {
			return errors.New("want a directory")
		}
		return setup.PackageFiles(fs.Arg(0))
	case "refresh-install":
		// Not listed: the agent has systemd run it after an update.
		if os.Geteuid() != 0 {
			return errors.New("run this as root")
		}
		return setup.Refresh(ctx)
	case "upgrade-package":
		// Not listed: the agent has systemd run it to install an update.
		if os.Geteuid() != 0 {
			return errors.New("run this as root")
		}
		if fs.NArg() != 4 {
			return errors.New("want a kind of package, a version, a log file and a status file")
		}
		return setup.UpgradePackage(ctx, fs.Arg(0), fs.Arg(1), fs.Arg(2), fs.Arg(3))
	case "stop-jobs":
		// Without the settings, or anything else that may be what failed.
		if os.Geteuid() != 0 {
			return errors.New("run this as root: sudo htc-zygote stop-jobs")
		}
		return stopJobs(ctx, os.Getenv, func(ctx context.Context, why string, crashed bool, invocation string) (bool, error) {
			return agent.StopJobs(ctx, agent.DefaultPaths(), why, crashed, invocation)
		})
	}
	command, ok := map[string]func(context.Context, *agent.Config, flags, []string) error{
		"run": runAgent, "status": status, "enrolled": enrolled, "pause": pause, "resume": resume, "enroll": enroll,
		"key": key, "logs": logs, "policy": policy, "remove": remove,
	}[args[0]]
	if !ok && args[0] != "install" && args[0] != "connect" {
		fs.Usage()
		return fmt.Errorf("there is no command %q", args[0])
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("run this as root: sudo htc-zygote %s", strings.Join(args, " "))
	}
	switch args[0] {
	case "install":
		return install(ctx, f)
	case "connect":
		return connectCommand(ctx, f)
	}
	cfg, err := settingsFor(args[0], runtime.GOOS, func() { agent.Starting(agent.DefaultPaths()) }, func() (*agent.Config, error) {
		if args[0] == "run" && f.config == agent.ConfigFile {
			// From what an earlier version of install kept.
			if done, err := agent.ConvertInstalled(); err != nil {
				fmt.Fprintln(os.Stderr, "htc-zygote: warning: the settings of htc-zygote install could not be written to", agent.InstallConf+":", err)
			} else if done != "" {
				fmt.Fprintln(os.Stderr, "htc-zygote: warning:", done)
			}
		}
		return agent.LoadConfig(f.config)
	}, func(err error) error {
		return agent.RefuseConfig(ctx, agent.DefaultPaths(), agent.NewRuntime(agent.DefaultPaths()), err)
	})
	if err != nil {
		return err
	}
	if args[0] != "run" { // the agent logs them
		for _, w := range cfg.Warnings() {
			fmt.Fprintln(os.Stderr, "htc-zygote: warning:", w)
		}
	}
	return command(ctx, cfg, f, fs.Args())
}

// settingsFor loads the settings for a command. On a Mac, where nothing
// reports how the agent ended, run calls starting first. If the settings
// cannot be used, run calls refuse, which stops what runs, and some commands go
// on with the default paths.
func settingsFor(command, goos string, starting func(), load func() (*agent.Config, error), refuse func(error) error) (*agent.Config, error) {
	if command == "run" && goos == "darwin" {
		starting()
	}
	cfg, err := load()
	if moved := (*agent.MovedError)(nil); errors.As(err, &moved) {
		// The agent's files and containers are elsewhere: touch nothing.
		return nil, err
	}
	if err == nil {
		return cfg, nil
	}
	switch command {
	case "run":
		// Containers of an earlier run must not go on under settings that
		// cannot be read.
		return nil, errors.Join(err, refuse(err))
	case "pause", "status", "logs", "remove":
		fmt.Fprintln(os.Stderr, "htc-zygote:", err)
		return agent.DefaultPaths(), nil
	}
	return nil, err
}

type flags struct {
	config, service, keys           string
	json, follow, yes, keepSettings bool
	forUID                          int
}

// checkSelf refuses, on a Mac, a program that anybody but root could change:
// launchd runs it as root.
func checkSelf(goos, self string, rootOnly func(string) error) error {
	if goos != "darwin" {
		return nil
	}
	path, err := filepath.EvalSymlinks(self)
	if err == nil {
		err = rootOnly(path)
	}
	if err != nil {
		return fmt.Errorf("refusing to run %s, which only root may be able to change: %w", self, err)
	}
	return nil
}

// handOffLimit is how long requests to the Docker sockets of components get
// to end, or to become streams, before the agent starts again.
const handOffLimit = 5 * time.Second

func runAgent(ctx context.Context, cfg *agent.Config, _ flags, _ []string) error {
	// The Docker sockets of components, and their streams, from the run before.
	handed := dockerproxy.Inherited()
	// Before the run is noted: a reload while it starts waits, and does not
	// end it.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	// Found before the program on disk is replaced.
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := checkSelf(runtime.GOOS, self, agent.CheckOwnedByRoot); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	running := self
	if _, err := os.Stat("/proc/self/exe"); err == nil {
		running = "/proc/self/exe" // even if the file has been replaced
	}
	sum, err := agent.SumOf(running)
	if err != nil {
		return err
	}
	var isolate []string
	if runtime.GOOS == "linux" && running == "/proc/self/exe" {
		// This very program, even after an update replaced the file.
		isolate = []string{running, "htc-zygote", "isolate"}
	}
	var installer *agent.Installer
	if runtime.GOOS == "darwin" {
		installer = agent.NewInstaller(version.Version, filepath.Join(cfg.StateDir(), "package"))
	} else if format := setup.PackageFormat(ctx); format != "" {
		installer = agent.NewPackageInstaller(version.Version, filepath.Join(cfg.StateDir(), "package"), format, func(v, log, status string) error {
			return setup.StartUpgrade(ctx, format, v, log, status)
		})
	}
	a, unlock, err := agent.New(cfg, agent.Options{Program: &agent.Program{
		Path: self, Sum: sum, Notice: setup.Stale(), Installer: installer,
		Mode: func(ctx context.Context) string { return setup.SelfUpdate(ctx, cfg) },
	}, IsolationCommand: isolate, DockerHanded: handed})
	if err != nil {
		return err
	}
	defer unlock()
	for _, w := range cfg.Warnings() {
		a.Log().Warn(w)
	}
	if isolate != nil {
		// Only the process that keeps the isolation uses CAP_NET_ADMIN.
		if err := isolatechild.SetAside(); err != nil {
			a.Log().Warn("could not set CAP_NET_ADMIN aside for the process that keeps the isolation", "error", err)
		}
	}
	if a.OnTrial() {
		// Until this is done a signal ends the program and nothing else.
		if err := a.Prove(ctx); err != nil {
			return fmt.Errorf("this version does not work here: %w", err)
		}
	}
	if notice := setup.Stale(); notice != "" && setup.SelfUpdate(ctx, cfg) == api.SelfUpdateOn {
		a.SetNotice(refresh(ctx, a.Log(), notice, setup.RefreshOutside, setup.Stale))
	}
	listener, err := agent.ListenControl(cfg)
	if err != nil {
		return err
	}
	// net/http recovers a handler that panics; the stack goes to the agent's
	// log.
	server := &http.Server{Handler: a.Control(stop), ReadHeaderTimeout: 10 * time.Second,
		ErrorLog: slog.NewLogLogger(a.Log().Handler(), slog.LevelError)}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	if runtime.GOOS == "darwin" {
		// The Mac app's: status, pause and resume, for the user at the screen.
		if console, err := agent.ListenConsole(cfg); err != nil {
			a.Log().Error("the Mac app cannot reach the agent", "error", err)
		} else {
			consoleServer := agent.ServeConsole(console, a.Console())
			defer func() { _ = consoleServer.Close() }()
		}
	}

	leave := make(chan struct{})
	go func() {
		<-hup
		close(leave)
	}()
	if err := started(); err != nil {
		return err
	}
	a.Log().Info("htc-zygote started", "version", version.Version, "service", cfg.Service)
	a.Run(ctx, leave)
	if a.Replaced() {
		slog.Info("a new version is in place; containers keep running")
		if err := dockerproxy.Store(a.HandOffDocker(handOffLimit)); err != nil {
			slog.Warn("could not keep the streams of jobs' containers for the next run", "error", err)
		}
		return nil // systemd starts it
	}
	select {
	case <-leave:
		slog.Info("starting again; containers keep running")
		_ = server.Close()
		env := os.Environ()
		if files := a.HandOffDocker(handOffLimit); len(files) > 0 {
			entry, err := dockerproxy.ForExec(files)
			if err != nil {
				slog.Warn("could not keep the Docker sockets of components for the next run", "error", err)
			} else {
				env = append(env, entry)
			}
		}
		unlock()
		return syscall.Exec(self, os.Args, env) //nolint:gosec // ourselves
	default:
		return nil
	}
}

// refresh rewrites the files of an installation by the installer that are
// from another version, once this version works. It returns what is still
// wrong.
func refresh(ctx context.Context, log *slog.Logger, notice string, outside func(context.Context) error, stale func() string) string {
	log.Info("rewriting the files of the installation", "why", notice)
	if err := outside(ctx); err != nil {
		log.Warn("could not rewrite the files of the installation", "error", err)
		return notice + " (could not rewrite them: " + err.Error() + ")"
	}
	if notice = stale(); notice != "" {
		log.Warn("the files of the installation are still from another version", "why", notice)
		return notice
	}
	log.Info("rewrote the files of the installation")
	return ""
}

// stopJobs is what systemd runs after the agent stops. If it did not exit
// cleanly, the end counts, and the components that run jobs stop only if the
// agent keeps failing; the end of an update on trial does not count. Run by
// hand, it stops them at once.
func stopJobs(ctx context.Context, getenv func(string) string, stop func(ctx context.Context, why string, crashed bool, invocation string) (bool, error)) error {
	why, act := agent.WhyStopJobs(getenv("SERVICE_RESULT"), getenv("EXIT_CODE"), getenv("EXIT_STATUS"))
	if !act {
		return nil
	}
	crashed := getenv("SERVICE_RESULT") != ""
	stopped, err := stop(ctx, why, crashed, getenv("INVOCATION_ID"))
	switch {
	case stopped:
		fmt.Fprintln(os.Stderr, "htc-zygote: stopped the components that run jobs:", why)
	case crashed && err == nil:
		fmt.Fprintln(os.Stderr, "htc-zygote: what runs jobs goes on until the agent keeps failing:", why)
	}
	return err
}

// started tells systemd that the agent is at work.
func started() error {
	address := os.Getenv("NOTIFY_SOCKET")
	if address == "" {
		return nil
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: address, Net: "unixgram"})
	if err != nil {
		return err
	}
	_, err = conn.Write([]byte("READY=1"))
	return errors.Join(err, conn.Close())
}

func install(ctx context.Context, f flags) error {
	if f.config != agent.ConfigFile {
		return fmt.Errorf("install takes no -config: the service reads %s", agent.ConfigFile)
	}
	var keys []string
	switch {
	case f.service != "" && f.keys != "":
		var err error
		if keys, err = readKeys(f.keys); err != nil {
			return err
		}
	case f.service != "" || f.keys != "":
		return errors.New("want both -service and -release-keys")
	default:
		// The settings may be there already, from an earlier install or from
		// the file.
		if _, err := agent.LoadConfig(f.config); err != nil {
			return fmt.Errorf("want -service and -release-keys: %w", err)
		}
	}
	if runtime.GOOS != "darwin" {
		if _, err := docker.New(agent.DockerSocket).Info(ctx); err != nil {
			return fmt.Errorf("%w. Install Docker 25 or later, or start it, and try again", err)
		}
	}
	return setup.Install(ctx, f.service, keys)
}

// readKeys reads release keys, one on each line.
func readKeys(path string) ([]string, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	} else {
		data, err = os.ReadFile(path) //nolint:gosec // the file that the owner names
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		pub, err := release.ParsePublicKey(line)
		if err != nil {
			return nil, fmt.Errorf("release key: %w", err)
		}
		fmt.Println("Trusting releases signed by the key with SHA-256", release.Fingerprint(pub))
		keys = append(keys, line)
	}
	return keys, nil
}

// ask sends a command to the running agent.
func ask(ctx context.Context, cfg *agent.Config, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+path, nil) //nolint:gosec // the agent's own socket
	if err != nil {
		return nil, err
	}
	resp, err := agent.Dial(cfg).Do(req) //nolint:gosec // the agent's own socket
	if agent.NotRunning(err) {
		return nil, fmt.Errorf("the agent is not running; start it with: systemctl start htc-zygote (%w)", err)
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, errors.New(strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

// person returns who runs this command, as "uid:N": the one who signed in, or
// who called sudo, if that is known.
func person() string {
	login, _ := os.ReadFile("/proc/self/loginuid")
	for _, s := range []string{strings.TrimSpace(string(login)), os.Getenv("SUDO_UID")} {
		if uid, err := strconv.ParseUint(s, 10, 32); err == nil && uid != 1<<32-1 { // that means nobody signed in
			return "uid:" + strconv.FormatUint(uid, 10)
		}
	}
	return "uid:" + strconv.Itoa(os.Getuid())
}

func pause(ctx context.Context, cfg *agent.Config, _ flags, _ []string) error {
	resp, err := ask(ctx, cfg, http.MethodPost, "/pause?by="+person())
	if agent.NotRunning(err) {
		if err := agent.PauseStopped(ctx, cfg, person()); err != nil {
			return err
		}
		fmt.Println("Paused. Nothing runs for others on this machine until you resume.")
		return nil
	}
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	fmt.Println("Paused. Work has a minute to leave, and then everything is stopped.")
	fmt.Println("It stays so, also after a reboot, until: sudo htc-zygote resume")
	return nil
}

func resume(ctx context.Context, cfg *agent.Config, _ flags, _ []string) error {
	resp, err := ask(ctx, cfg, http.MethodPost, "/resume?by="+person())
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	fmt.Println("Resumed.")
	return nil
}

func status(ctx context.Context, cfg *agent.Config, f flags, _ []string) error {
	resp, err := ask(ctx, cfg, http.MethodGet, "/status")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var o agent.Overview
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		return err
	}
	if f.json {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(o)
	}
	describe(os.Stdout, &o)
	if cfg.JSONFile() != "" {
		fmt.Printf("\n%s is read in this release only. Its settings in HTCondor's configuration, for a file in %s:\n\n%s",
			cfg.JSONFile(), agent.ConfigDir, cfg.JSONAsConf())
	}
	return nil
}

// problems tells the owner what keeps the machine from running as it should.
func problems(say func(format string, args ...any), o *agent.Overview) {
	if o.DockerProblem != "" {
		say("%s cannot be used: %s", runner, o.DockerProblem)
	}
	if o.Status.RolledBack {
		say("A newer release did not work here, so the previous one runs. To try it again: sudo htc-zygote resume")
	}
	if o.Status.Refused != "" {
		say("Not applied: %s", o.Status.Refused)
	}
	if o.AllowLacks != "" {
		say("%s", o.AllowLacks)
	}
	if o.Status.UpdateError != "" {
		say("Update of htc-zygote: %s", o.Status.UpdateError)
	}
	if o.Status.InstallProblem != "" {
		say("Installation: %s", o.Status.InstallProblem)
	}
}

// describe tells the owner what the agent knows, most important first.
func describe(w io.Writer, o *agent.Overview) {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	switch {
	case o.Status.OwnerPaused:
		say("Paused by you. To take work again: sudo htc-zygote resume")
	case o.Revoked:
		say("%s has removed this machine. Nothing runs.", o.Service)
	case o.EnrolledElsewhere != "":
		say("Enrolled with %s. The settings name %s, which has yet to answer; until it does, what runs goes on.", o.EnrolledElsewhere, o.Service)
	case !o.Enrolled && o.Awaiting != nil:
		say("%s", awaiting(o.Awaiting))
	case !o.Enrolled:
		say("Not enrolled yet. To connect this machine to %s: sudo htc-zygote enroll", o.Service)
	case o.Idle != "":
		say("Nothing runs: %s.", o.Idle)
	case o.Trial:
		say("Starting %s.", o.Release)
	default:
		say("Running %s.", o.Release)
	}
	if now := now(o); now != "" {
		say("%s", now)
	}
	problems(say, o)
	if o.ServiceProblem != "" && (o.Enrolled || o.EnrolledElsewhere != "" || o.Awaiting != nil && o.Awaiting.Ended == "") {
		say("Service: %s", o.ServiceProblem)
		if o.OfflineLimitHours > 0 && o.OfflineHours > 0.05 {
			say("It has been out of reach for %.1f hours. After %.0f, everything stops.", o.OfflineHours, o.OfflineLimitHours)
		}
	}
	say("Audit trail: what this program does is always recorded, and sent to the service.%s", waiting(o, o.AuditWaiting, "record"))
	if o.Status.SendsLogs {
		say("Logs: sent to the service, without the output of jobs. To keep them here, set ZYGOTE_SEND_LOGS = False.%s", waiting(o, o.LogsWaiting, "line"))
	} else {
		say("Logs: kept on this machine, as its settings say.")
	}
	if o.SendProblem != "" && o.Enrolled {
		say("Sending them does not work at the moment: %s", o.SendProblem)
	}
	if len(o.Settings) > 0 {
		say("")
		t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(t, "SETTING\tFROM")
		for _, name := range agent.Knobs {
			if from, ok := o.Settings[name]; ok {
				_, _ = fmt.Fprintf(t, "%s\t%s\n", name, origin(from))
			}
		}
		_ = t.Flush()
	}
	if len(o.ReleaseKeys) > 0 {
		say("")
		releaseKeys(w, o.ReleaseKeys)
	}
	if len(o.Status.Components) > 0 {
		say("")
		t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(t, "COMPONENT\tSTATE\tSINCE\tPROBLEM")
		for _, c := range o.Status.Components {
			_, _ = fmt.Fprintf(t, "%s\t%s\t%s\t%s\n", c.Name, c.State, c.Since.Local().Format("Jan _2 15:04"), strings.ReplaceAll(c.Error, "\n", "; "))
		}
		_ = t.Flush()
	}
	if o.Activity != nil && len(o.Activity.Reports) > 0 {
		say("")
		reports(w, o.Activity.Reports)
	}
}

// releaseKeys lists the keys that the machine trusts to sign releases, and
// where each came from.
func releaseKeys(w io.Writer, keys []agent.ReleaseKey) {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(t, "RELEASE KEY\tFROM\tSIGNS")
	for _, k := range keys {
		from := origin(k.From)
		if k.EndorsedBy != "" {
			from = "endorsed by " + k.EndorsedBy
			if k.Issued != nil {
				from += " on " + k.Issued.UTC().Format(time.DateOnly)
			}
		}
		signs := k.Signs
		if k.Note != "" {
			signs += " (" + k.Note + ")"
		}
		if k.Problem != "" {
			signs = "nothing: the endorsement " + k.Problem
		}
		_, _ = fmt.Fprintf(t, "%s\t%s\t%s\n", k.ID, from, signs)
	}
	_ = t.Flush()
}

// now says what the machine does at the moment, unless the first line has
// said it.
func now(o *agent.Overview) string {
	if a := o.Activity; a != nil && a.State != "" && !o.Status.OwnerPaused {
		return fmt.Sprintf("Now %s: %s.", stateNames[a.State], a.Why)
	}
	return ""
}

// reports lists what each component's last report says.
func reports(w io.Writer, list []agent.ComponentReport) {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(t, "COMPONENT\tJOBS FINISHED\tSTOPPED EARLY\tDATA IN\tDATA OUT")
	for _, r := range list {
		switch {
		case r.Error != "" && r.At.IsZero():
			_, _ = fmt.Fprintf(t, "%s\tcannot be read: %s\n", r.Component, strings.ReplaceAll(r.Error, "\n", "; "))
		case r.At.IsZero():
			_, _ = fmt.Fprintf(t, "%s\tnot read yet\n", r.Component)
		default:
			_, _ = fmt.Fprintf(t, "%s\t%d\t%d\t%s\t%s\n", r.Component, r.JobsDone, r.JobsCut, bytesText(r.BytesIn), bytesText(r.BytesOut))
		}
	}
	_ = t.Flush()
	_, _ = fmt.Fprintln(w, "Since each component last started.")
}

// stateNames are the names of the machine's states for its owner.
var stateNames = map[string]string{
	agent.StateWorking:  "running jobs",
	agent.StateReady:    "ready for jobs",
	agent.StateOwner:    "in use by you",
	agent.StatePaused:   "paused",
	agent.StateUpdating: "updating",
	agent.StateProblem:  "not working",
}

// bytesText says how much data a count of bytes is.
func bytesText(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, suffix := float64(n), "kMGTPE"
	i := -1
	for v >= unit && i < len(suffix)-1 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %cB", v, suffix[i])
}

// origin says where a setting came from.
func origin(from string) string {
	if from == agent.FromState {
		return "htc-zygote install"
	}
	return from
}

// awaiting says where a machine stands that its owner accepted and staff have
// yet to approve, or did not.
func awaiting(w *agent.Awaiting) string {
	switch w.Ended {
	case api.HostRefused:
		return "Staff turned this machine down. Nothing runs. To ask again: sudo htc-zygote enroll"
	case api.HostLapsed:
		return "Staff did not approve this machine in time. Nothing runs. To ask again: sudo htc-zygote enroll"
	}
	text := "Waiting for staff to approve this machine. Nothing runs until they do."
	if w.Owner != "" {
		text = "Accepted by " + w.Owner + ". " + text
	}
	if !w.Until.IsZero() {
		text += " They have until " + w.Until.Local().Format("Jan _2 15:04") + "."
	}
	return text
}

// waiting says how much the service does not have yet, if that is worth it.
func waiting(o *agent.Overview, n int64, what string) string {
	if n < 100 && o.Enrolled {
		return "" // on its way
	}
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf(" %d %s wait here.", n, what)
}

func enroll(ctx context.Context, cfg *agent.Config, _ flags, _ []string) error {
	resp, err := ask(ctx, cfg, http.MethodPost, "/enroll")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return showEnrollment(ctx, os.Stdout, json.NewDecoder(resp.Body))
}

// showEnrollment prints what the agent says while it enrolls the machine.
func showEnrollment(ctx context.Context, w io.Writer, dec *json.Decoder) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	accepted := false
	for {
		var ev agent.EnrollEvent
		if err := dec.Decode(&ev); err != nil {
			switch {
			case accepted:
				say("Stopped watching. The machine goes on waiting, and starts by itself once staff approve it.\n")
				say("To see where it stands: sudo htc-zygote status\n")
				return nil
			case ctx.Err() != nil:
				return errors.New("stopped. To go on later: sudo htc-zygote enroll")
			}
			return errors.New("the agent stopped. To try again: sudo htc-zygote enroll")
		}
		switch {
		case ev.Code != nil:
			address := ev.Code.VerificationURIComplete
			if address == "" {
				address = ev.Code.VerificationURI
			}
			say("\nTo connect this machine, open this address in a browser, on any device:\n\n    %s\n\n", address)
			say("Sign in there and check that it shows this code:\n\n    %s\n\n", ev.Code.UserCode)
			say("Waiting. The code is good for %d minutes.\n", (ev.Code.ExpiresIn+59)/60)
		case ev.Awaiting != nil:
			accepted = true
			say("Accepted by %s. Waiting for staff to approve it.\n", ev.Awaiting.Owner)
			if !ev.Awaiting.Until.IsZero() {
				say("They have until %s. This may be closed: the machine goes on waiting.\n", ev.Awaiting.Until.Local().Format("Jan _2 15:04"))
			}
		case ev.Note != "":
			say("%s\n", ev.Note)
		case ev.Fail != "":
			return errors.New(ev.Fail)
		case ev.Done:
			say("This machine is enrolled.\n")
			return nil
		}
	}
}

// enrolled fails if the machine is not enrolled. A key that was registered
// beforehand takes the agent a moment to find out.
func enrolled(ctx context.Context, cfg *agent.Config, _ flags, _ []string) error {
	for range 20 {
		var o agent.Overview
		resp, err := ask(ctx, cfg, http.MethodGet, "/status")
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&o)
			_ = resp.Body.Close()
		}
		// Right after an upgrade it may be just starting.
		if err != nil && !agent.NotRunning(err) || o.Enrolled {
			return err
		}
		if o.ServiceProblem != "" {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("this machine is not enrolled")
}

func key(_ context.Context, cfg *agent.Config, _ flags, _ []string) error {
	pub, err := agent.PublicKey(cfg)
	if err != nil {
		return err
	}
	fmt.Printf("SHA-256:     %s\nThumbprint:  %s\nPublic key:\n%s\n",
		release.Fingerprint(pub), api.KeyThumbprint(pub), release.FormatPublicKey(pub))
	return nil
}

func policy(_ context.Context, cfg *agent.Config, _ flags, _ []string) error {
	if lacks := cfg.AllowLacks(); lacks != "" {
		fmt.Fprintln(os.Stderr, lacks)
	}
	fmt.Print(cfg.PolicyText())
	return nil
}

func logs(ctx context.Context, cfg *agent.Config, f flags, args []string) error {
	if len(args) == 0 {
		name, argv := "journalctl", []string{"--unit", "htc-zygote", "--lines", "200", "--no-pager"}
		if f.follow {
			argv = append(argv, "--follow")
		}
		if runtime.GOOS == "darwin" {
			name, argv = "/usr/bin/tail", []string{"-n", "200", setup.DaemonLog}
			if f.follow {
				argv = append([]string{"-F"}, argv...)
			}
		}
		cmd := exec.CommandContext(ctx, name, argv...) //nolint:gosec // fixed arguments
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	d := agent.NewRuntime(cfg)
	names, id, err := agent.FindComponent(ctx, cfg, d, args[0])
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("%s has no container at the moment; there is one for: %s", args[0], strings.Join(names, ", "))
	}
	if err := d.Logs(ctx, id, 200, f.follow, os.Stdout); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func remove(ctx context.Context, cfg *agent.Config, f flags, _ []string) error {
	if !f.yes {
		ok, err := confirm("This stops all work for others on this machine and deletes everything that htc-zygote installed or made. Go on?")
		if err != nil || !ok {
			return errors.Join(err, errors.New("nothing was changed"))
		}
	}
	fmt.Println("Stopping.")
	if err := setup.Stop(ctx); err != nil {
		return err
	}
	if resp, err := ask(ctx, cfg, http.MethodPost, "/stop"); err == nil { // one not started by systemd
		_ = resp.Body.Close()
	}
	unlock, err := agent.WaitForLock(ctx, cfg, time.Minute)
	if err != nil {
		return err
	}
	defer unlock()
	if err := agent.StopAll(ctx, cfg, agent.NewRuntime(cfg), true); err != nil {
		return fmt.Errorf("some things are left, so the settings were kept; try again once this is solved: %w", err)
	}
	if f.keepSettings {
		return nil
	}
	if err := setup.RemoveFiles(ctx, cfg); err != nil {
		return err
	}
	if setup.Packaged(ctx) {
		fmt.Println("Removed all but the package itself; your package manager can remove that.")
		return nil
	}
	fmt.Println("Removed.")
	return nil
}

// confirm asks at the terminal, since standard input may be a script.
func confirm(question string) (bool, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false, errors.New("there is no terminal to ask at; use -yes")
	}
	defer func() { _ = tty.Close() }()
	if _, err := fmt.Fprintf(tty, "%s [y/N] ", question); err != nil {
		return false, err
	}
	buf := make([]byte, 64)
	n, err := tty.Read(buf)
	answer := strings.ToLower(string(bytes.TrimSpace(buf[:n])))
	return answer == "y" || answer == "yes", err
}
