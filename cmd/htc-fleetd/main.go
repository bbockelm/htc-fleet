// Command htc-fleetd is the web service for a fleet of hosts. People sign in
// to add their machines; staff choose which signed release each one runs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/installer"
	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/demo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	"github.com/bbockelm/htc-fleet/internal/fleetd/server"
	"github.com/bbockelm/htc-fleet/version"
)

const usage = `Usage:
  htc-fleetd serve [-config FILE] [-log-level LEVEL]   run the service
  htc-fleetd check [-config FILE]                      check the configuration file and the repository
  htc-fleetd convert-config FILE.json                  print a configuration file of earlier releases
                                                       as HTCondor configuration
  htc-fleetd check-repo -key PUBFILE [-branch NAME] REPOSITORY
                                                       check a repository of releases and profiles
  htc-fleetd keygen FILE                               make a signing key for pool tokens
  htc-fleetd healthcheck [-config FILE] [URL]          exit 0 if the service is well; it is looked for
                                                       where the configuration has it, or at URL
  htc-fleetd demo [-dir DIR] ...                       try it on this machine (demo -h lists the options)
  htc-fleetd version

FILE is HTCondor configuration, or the JSON form of earlier releases if its
name ends in .json or it starts with '{'. Without -config it is
/etc/htc-fleetd/htc-fleetd.json if that exists and is not the sample that a
package installed, unchanged, and otherwise /etc/htc-fleetd/htc-fleetd.conf.
` + toolUsage

const (
	defaultConfig = "/etc/htc-fleetd/htc-fleetd.conf"
	// jsonConfig is the file of earlier releases. While it is there, and
	// is not the unchanged sample, it is read instead, so that an upgrade
	// keeps the configuration that works.
	jsonConfig = "/etc/htc-fleetd/htc-fleetd.json"
)

// configFlag adds -config to fs.
func configFlag(fs *flag.FlagSet) *string {
	return fs.String("config", "", "the configuration `file` (default "+defaultConfig+", or "+jsonConfig+" while it exists and is not the sample)")
}

// loadConfig loads the file that -config names, or the default one.
func loadConfig(file string) (*config.Config, error) {
	if file != "" {
		return config.Load(file)
	}
	return config.LoadDefault(jsonConfig, defaultConfig)
}

// renderInstaller makes the script that installs htc-zygote on a machine.
func renderInstaller(p server.InstallerParams) ([]byte, error) {
	builds := map[string]installer.Build{}
	for arch, b := range p.Builds {
		builds[arch] = installer.Build(b)
	}
	return installer.Render(installer.Params{ServiceURL: p.ServiceURL, ReleaseKeys: p.ReleaseKeys, Builds: builds})
}

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "htc-fleetd:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fs := flag.NewFlagSet("htc-fleetd "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "serve":
		return serve(ctx, fs, args[1:])
	case "check":
		file := configFlag(fs)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		cfg, err := loadConfig(*file)
		if err != nil {
			return err
		}
		for _, w := range cfg.Warnings() {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		return errors.Join(server.CheckAuditReader(cfg), server.CheckAdvertiser(cfg), checkRepo(ctx, cfg), checkBuilds(cfg))
	case "convert-config":
		return convertConfig(fs, args[1:])
	case "check-repo":
		return checkRepoArgs(ctx, fs, args[1:])
	case "keygen":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("want the name of the file to make")
		}
		return mint.CreateKey(fs.Arg(0))
	case "healthcheck":
		file := configFlag(fs)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return healthcheck(ctx, http.DefaultClient, fs.Arg(0))
		}
		cfg, err := loadConfig(*file)
		if err != nil {
			return err
		}
		client, url, err := local(cfg)
		if err != nil {
			return err
		}
		return healthcheck(ctx, client, url)
	case "demo":
		return runDemo(ctx, fs, args[1:])
	case "login", "logout", "machines", "status", "logs":
		return newTool().run(ctx, fs, args[0], args[1:])
	case "version", "-version", "--version":
		fmt.Println("htc-fleetd", version.Version, version.Commit)
		return nil
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

func logger(level string, json bool) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, err
	}
	opts := &slog.HandlerOptions{Level: l}
	if json {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts)), nil
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts)), nil
}

func serve(ctx context.Context, fs *flag.FlagSet, args []string) error {
	file := configFlag(fs)
	level := fs.String("log-level", "info", "debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log, err := logger(*level, true)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(*file)
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv, err := server.New(ctx, cfg, server.Options{Logger: log, Installer: renderInstaller})
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	return srv.Run(ctx, ln)
}

// convertConfig prints a JSON configuration file as HTCondor configuration.
func convertConfig(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("want the configuration file to convert")
	}
	out, warnings, err := config.Convert(fs.Arg(0))
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "warning:", w)
	}
	_, err = os.Stdout.Write(out)
	return err
}

func runDemo(ctx context.Context, fs *flag.FlagSet, args []string) error {
	var o demo.Options
	fs.StringVar(&o.Dir, "dir", "fleetd-demo", "`directory` for everything the demo makes")
	fs.StringVar(&o.Listen, "listen", "127.0.0.1:8380", "`address` of the service")
	fs.StringVar(&o.IDPListen, "idp-listen", "127.0.0.1:8381", "`address` of the identity provider")
	fs.StringVar(&o.PublicURL, "public-url", "", "`URL` at which browsers and hosts reach the service (default http://localhost:PORT)")
	fs.StringVar(&o.ReadyFile, "ready-file", "", "write the settings to this `file`, as JSON, once the demo is up")
	fs.StringVar(&o.TLSCertFile, "tls-cert", "", "serve https with the certificate in this PEM `file`, as hosts need it")
	fs.StringVar(&o.TLSKeyFile, "tls-key", "", "the private key of -tls-cert, in this PEM `file`")
	fs.StringVar(&o.ZygoteDir, "zygote-dir", "", "`directory` of htc-zygote-linux-ARCH files to offer")
	fs.Func("release-key", "also trust the release key in this `file`, such as the one that signed the builds' update.json; may be repeated",
		func(f string) error { o.ReleaseKeys = append(o.ReleaseKeys, f); return nil })
	fs.IntVar(&o.Machines, "machines", 5, "`number` of pretend machines to start with")
	level := fs.String("log-level", "warn", "debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (o.TLSCertFile == "") != (o.TLSKeyFile == "") {
		return errors.New("-tls-cert and -tls-key go together")
	}
	var err error
	if o.Logger, err = logger(*level, false); err != nil {
		return err
	}
	o.Out, o.Installer = os.Stdout, renderInstaller
	return demo.Run(ctx, o)
}

func checkRepoArgs(ctx context.Context, fs *flag.FlagSet, args []string) error {
	cfg := &config.Config{}
	fs.Func("key", "the `file` of a public key that may sign releases; may be repeated", func(s string) error {
		if !strings.Contains(s, ":") {
			var err error
			if s, err = filepath.Abs(s); err != nil {
				return err
			}
		}
		cfg.ReleaseKeys = append(cfg.ReleaseKeys, s)
		return nil
	})
	fs.StringVar(&cfg.Git.Branch, "branch", "main", "the `branch` to check")
	fs.StringVar(&cfg.Git.TokenFile, "token-file", "", "a `file` with a token for an https repository")
	fs.StringVar(&cfg.Git.SSHKeyFile, "ssh-key-file", "", "a deploy key `file`")
	fs.StringVar(&cfg.Git.SSHKnownHostsFile, "ssh-known-hosts-file", "", "a known_hosts `file`")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("want one repository")
	}
	cfg.Git.Repository = fs.Arg(0)
	if fi, err := os.Stat(cfg.Git.Repository); err == nil && fi.IsDir() {
		if cfg.Git.Repository, err = filepath.Abs(cfg.Git.Repository); err != nil {
			return err
		}
	}
	if err := cfg.FinishRepository(); err != nil {
		return err
	}
	return checkRepo(ctx, cfg)
}

func checkRepo(ctx context.Context, cfg *config.Config) error {
	dir, err := os.MkdirTemp("", "htc-fleetd-check-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	repo := &fleetrepo.Repo{Config: cfg.Git, TempDir: dir}
	commit, files, err := repo.Files(ctx, cfg.Git.Branch)
	if err != nil {
		return err
	}
	snap, err := fleetrepo.ParseFor(commit, files, cfg.Keys(), cfg.PublicURL, time.Now())
	if err != nil {
		return fmt.Errorf("commit %s would be refused:\n%w", commit, err)
	}
	fmt.Printf("commit %s is good\n", commit)
	for _, line := range endorsementLines(snap, cfg.PublicURL, time.Now()) {
		fmt.Println(line)
	}
	for _, n := range snap.ReleaseNames() {
		fmt.Printf("  release %s  %s\n", n, snap.Releases[n].Digest)
	}
	for _, n := range snap.ProfileNames() {
		fmt.Printf("  profile %s  runs %s\n", n, snap.Profiles[n].Release)
	}
	switch u := snap.Fleet.Updates; {
	case !u.Offer:
		fmt.Println("  updates of htc-zygote are not offered")
	case len(u.OnlyProfiles) > 0:
		fmt.Printf("  updates of htc-zygote are offered over %v to the profiles %s\n", u.Spread.D(), strings.Join(u.OnlyProfiles, ", "))
	default:
		fmt.Printf("  updates of htc-zygote are offered over %v\n", u.Spread.D())
	}
	switch {
	case snap.Fleet.DefaultProfile != "":
		fmt.Printf("  new machines get the profile %s\n", snap.Fleet.DefaultProfile)
	case cfg.DefaultProfile != "":
		if snap.Profiles[cfg.DefaultProfile] == nil {
			return fmt.Errorf("default_profile in the configuration file is %q, which is not in the repository", cfg.DefaultProfile)
		}
		fmt.Printf("  new machines get the profile %s, from the configuration file; the repository sets no FLEET_DEFAULT_PROFILE\n", cfg.DefaultProfile)
	default:
		fmt.Println("  new machines get no profile until staff choose one")
	}
	if p := snap.Fleet.DefaultProfileWSL; p != "" {
		fmt.Printf("  new Windows PCs get the profile %s\n", p)
	}
	if p := snap.Fleet.DefaultProfileMac; p != "" {
		fmt.Printf("  new Macs get the profile %s\n", p)
	}
	return nil
}

// endorsementLines say what each endorsed key of a commit may sign at now,
// and warn of what is wrong in it that does not refuse it.
func endorsementLines(snap *fleetrepo.Snapshot, fleet string, now time.Time) []string {
	var out []string
	for _, d := range snap.Trust.Endorsed() {
		what := d.Scope()
		if why := d.Problem(fleet, now); why != "" {
			what = "nothing: the endorsement " + why
		}
		out = append(out, fmt.Sprintf("  key %s  endorsed by %s: %s", d.KeyID, d.By, what))
	}
	for _, n := range snap.Notes(now) {
		out = append(out, "  warning: "+n)
	}
	return out
}

// checkBuilds says what the service has to install and update hosts with. A
// service without either is complete, so nothing here is an error but a file
// that cannot be read.
func checkBuilds(cfg *config.Config) error {
	set, err := builds.New(cfg.ZygoteDir)
	if err != nil {
		return err
	}
	all, err := set.All()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Println("there are no builds of htc-zygote to install machines with")
		return nil
	}
	for _, arch := range builds.Arches {
		if b := all[arch]; b != nil {
			fmt.Printf("build %s  %s\n", b.Name(), b.SHA256)
		}
	}
	if u, err := set.Update(cfg.Keys()); err != nil {
		fmt.Printf("no update is offered: %v\n", err)
	} else {
		fmt.Printf("update to htc-zygote %s, epoch %d\n", u.Version, u.Epoch)
	}
	pkgs, err := set.Packages(cfg.Keys())
	for _, p := range pkgs {
		fmt.Printf("package %s  %s\n", p.Name, p.SHA256)
	}
	if err != nil {
		fmt.Printf("packages: %v\n", err)
	} else if len(pkgs) == 0 {
		fmt.Println("there are no packages of htc-zygote to offer")
	}
	if m := builds.Mac(); m != nil {
		checkInstaller(set, "Mac package", m.Name, m.SHA256)
	}
	if w := builds.Windows(); w != nil {
		checkInstaller(set, "MSI", w.Name, w.SHA256)
		if w.Setup != nil {
			checkInstaller(set, "setup program", w.Setup.Name, w.Setup.SHA256)
		}
	}
	return nil
}

// checkInstaller says whether the Mac package, the MSI or the setup program
// that this program was built with is beside the builds.
func checkInstaller(set *builds.Set, what, name, sum string) {
	p, err := set.Installer(name, sum)
	switch {
	case err != nil:
		fmt.Printf("%s %s is not offered: %v\n", what, name, err)
	case p == nil:
		fmt.Printf("%s %s is not offered: it is not beside the builds\n", what, name)
	default:
		fmt.Printf("%s %s  %s\n", what, p.Name, p.SHA256)
	}
}

// local returns the URL of the service that cfg describes, and a client that
// reaches it on this machine rather than through a proxy or the DNS.
func local(cfg *config.Config) (*http.Client, string, error) {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return nil, "", err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "localhost"
	}
	addr := net.JoinHostPort(host, port)
	if cfg.TLSCertFile == "" {
		return &http.Client{Transport: &http.Transport{}}, "http://" + addr, nil
	}
	// The certificate is for the public name.
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}, cfg.PublicURL, nil
}

func healthcheck(ctx context.Context, client *http.Client, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/healthz", nil) //nolint:gosec // the operator names the URL
	if err != nil {
		return err
	}
	resp, err := client.Do(req) //nolint:gosec // as above
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the service answered %s", resp.Status)
	}
	return nil
}
