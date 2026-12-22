package fleetrepo

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
)

const (
	releaseDir     = "releases/"
	endorsementDir = "endorsements/"
	profileDir     = "profiles/"
	fleetFile      = "fleet.json"
	fleetConf      = "fleet.conf"
	confExt        = ".conf"
)

// Limits on what is taken from a repository.
const (
	maxFile     = 4 << 20
	maxFiles    = 1000
	maxTotal    = 64 << 20
	maxPack     = 256 << 20 // any one file git writes while fetching
	gitTimeout  = 2 * time.Minute
	maxGitError = 2000
)

// Repo is the remote repository. Nothing of it is ever checked out: each read
// fetches one commit into a new bare repository, reads blobs, and deletes it.
type Repo struct {
	Config config.Git
	// TempDir is where the bare repositories go.
	TempDir string
	// TokenSetting names Config.TokenFile in errors, as the configuration
	// does; git.token_file if it is empty.
	TokenSetting string
}

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Head asks for the commit at the tip of a branch.
func (r *Repo) Head(ctx context.Context, branch string) (string, error) {
	var commit string
	err := r.withGit(ctx, func(g *git) error {
		ref := "refs/heads/" + branch
		out, err := g.run(ctx, "ls-remote", "--", r.Config.Repository, ref)
		if err != nil {
			return err
		}
		id, rest, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
		if rest != ref || !commitRE.MatchString(id) {
			return fmt.Errorf("the repository has no branch %s", branch)
		}
		commit = id
		return nil
	})
	return commit, err
}

// ContentError is what is wrong with the files of a commit: reading the commit
// again gives the same. Any other error of Files may not happen again.
type ContentError struct{ Err error }

func (e *ContentError) Error() string { return e.Err.Error() }
func (e *ContentError) Unwrap() error { return e.Err }

// Files reads the releases and profiles at the tip of a branch.
func (r *Repo) Files(ctx context.Context, branch string) (commit string, files map[string][]byte, err error) {
	err = r.withGit(ctx, func(g *git) error {
		if _, err := g.run(ctx, "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head",
			"--", r.Config.Repository, "+refs/heads/"+branch+":refs/heads/fetched"); err != nil {
			return err
		}
		out, err := g.run(ctx, "rev-parse", "--verify", "refs/heads/fetched^{commit}")
		if err != nil {
			return err
		}
		if commit = strings.TrimSpace(string(out)); !commitRE.MatchString(commit) {
			return fmt.Errorf("unexpected commit id %q", commit)
		}
		files, err = g.read(ctx, commit)
		return err
	})
	return commit, files, err
}

// read returns the JSON files under releases/ and endorsements/, the JSON and
// .conf files under profiles/, and fleet.json and fleet.conf.
func (g *git) read(ctx context.Context, commit string) (map[string][]byte, error) {
	out, err := g.run(ctx, "ls-tree", "-r", "-l", "-z", "--full-tree", commit, "--", releaseDir, endorsementDir, profileDir, fleetFile, fleetConf)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	var errs []error
	total := int64(0)
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		f := strings.Fields(meta) // mode, type, object, size
		if !ok || len(f) != 4 {
			return nil, fmt.Errorf("unexpected output from git: %q", entry)
		}
		if f[0] != "100644" && f[0] != "100755" {
			errs = append(errs, fmt.Errorf("%s: only regular files are allowed here, not links or submodules", name))
			continue
		}
		dir, _ := path.Split(name)
		if ext := path.Ext(name); ext != ".json" && (ext != confExt || dir == releaseDir || dir == endorsementDir) {
			continue
		}
		if dir != releaseDir && dir != endorsementDir && dir != profileDir && name != fleetFile && name != fleetConf {
			errs = append(errs, fmt.Errorf("%s: files in subdirectories are not read; move it up", name))
			continue
		}
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected output from git: %q", entry)
		}
		total += size
		if size > maxFile {
			errs = append(errs, fmt.Errorf("%s: %d bytes is too large; the limit is %d", name, size, maxFile))
			continue
		}
		if total > maxTotal || len(files) >= maxFiles {
			return nil, &ContentError{fmt.Errorf("the repository holds more than %d files or %d bytes of releases and profiles", maxFiles, maxTotal)}
		}
		if files[name], err = g.run(ctx, "cat-file", "blob", f[2]); err != nil {
			return nil, err
		}
	}
	if len(errs) > 0 {
		return files, &ContentError{errors.Join(errs...)}
	}
	return files, nil
}

// git is a bare repository and the environment to run git in.
type git struct {
	dir string
	env []string
}

func (r *Repo) withGit(ctx context.Context, fn func(*git) error) error {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	if err := os.MkdirAll(r.TempDir, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(r.TempDir, "fetch-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	g := &git{dir: filepath.Join(dir, "repo.git")}
	if err := g.setEnv(r.Config, cmp.Or(r.TokenSetting, "git.token_file"), dir); err != nil {
		return err
	}
	if _, err := g.run(ctx, "init", "--quiet", "--bare", "--template=", g.dir); err != nil {
		return err
	}
	return fn(g)
}

// setEnv gives git a configuration of its own, so that neither the user's
// settings nor the repository's can run anything.
func (g *git) setEnv(c config.Git, tokenSetting, dir string) error {
	settings := [][2]string{
		{"core.hooksPath", os.DevNull},
		{"core.fsmonitor", "false"},
		{"fetch.fsckObjects", "true"},
		{"fetch.recurseSubmodules", "false"},
		{"protocol.allow", "never"},
		{"gc.auto", "0"},
		{"maintenance.auto", "false"},
		{"http.followRedirects", "false"},
		{"credential.helper", ""},
	}
	var ssh string
	switch {
	case c.SSH():
		settings = append(settings, [2]string{"protocol.ssh.allow", "always"})
		ssh = strings.Join([]string{"ssh", "-F", os.DevNull, "-i", shellQuote(c.SSHKeyFile), "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
			"-o", "StrictHostKeyChecking=yes", "-o", shellQuote("UserKnownHostsFile=" + sshQuote(c.SSHKnownHostsFile)), "-o", "ConnectTimeout=20"}, " ")
	case filepath.IsAbs(c.Repository):
		// The path is the operator's choice, whoever owns it.
		settings = append(settings, [2]string{"protocol.file.allow", "always"},
			[2]string{"safe.directory", c.Repository}, [2]string{"safe.directory", filepath.Join(c.Repository, ".git")})
	default:
		u, err := url.Parse(c.Repository)
		if err != nil {
			return err
		}
		settings = append(settings, [2]string{"protocol." + u.Scheme + ".allow", "always"})
		if c.TokenFile != "" {
			token, err := config.ReadSecret(c.TokenFile)
			if err != nil {
				return fmt.Errorf("%s: %w", tokenSetting, err)
			}
			settings = append(settings, [2]string{"http." + u.Scheme + "://" + u.Host + "/.extraHeader",
				"Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(c.TokenUser+":"+token))})
		}
	}
	// A file rather than the environment: git clears its configuration
	// variables before it runs upload-pack on a local repository. It is
	// readable by this user only and deleted after the fetch.
	var conf strings.Builder
	for _, s := range settings {
		section, key, _ := cutLast(s[0], ".")
		name, sub, has := strings.Cut(section, ".")
		if has {
			fmt.Fprintf(&conf, "[%s %s]\n\t%s = %s\n", name, confQuote(sub), key, confQuote(s[1]))
		} else {
			fmt.Fprintf(&conf, "[%s]\n\t%s = %s\n", name, key, confQuote(s[1]))
		}
	}
	confFile := filepath.Join(dir, "config")
	if err := os.WriteFile(confFile, []byte(conf.String()), 0o600); err != nil {
		return err
	}
	g.env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + confFile,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_ATTR_NOSYSTEM=1",
	}
	if ssh != "" {
		g.env = append(g.env, "GIT_SSH_COMMAND="+ssh, "GIT_SSH_VARIANT=ssh")
	}
	for _, n := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(n); v != "" {
			g.env = append(g.env, n+"="+v)
		}
	}
	return nil
}

func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

func confQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func sshQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, "") + `"` }

// run runs git under a limit on the size of the files it may write.
func (g *git) run(ctx context.Context, args ...string) ([]byte, error) {
	script := "ulimit -f " + strconv.Itoa(maxPack/512) + ` && exec git "$@"`
	full := append([]string{"-c", script, "git", "--git-dir=" + g.dir}, args...)
	if args[0] == "init" {
		full = append([]string{"-c", script, "git"}, args...)
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", full...) //nolint:gosec // arguments are passed as they are, not through the shell
	cmd.Env = g.env
	cmd.Dir = filepath.Dir(g.dir)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &stdout, max: maxTotal}
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: maxGitError, drop: true}
	setGroup(cmd)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("git %s took too long or was interrupted", args[0])
		} else {
			err = fmt.Errorf("git %s: %w", args[0], err)
		}
		if msg := strings.TrimSpace(strings.ToValidUTF8(stderr.String(), "")); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

// limitedBuffer fails, or with drop goes on without storing, past max bytes.
type limitedBuffer struct {
	buf  *bytes.Buffer
	max  int
	drop bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); len(p) > room {
		if !l.drop {
			return 0, errors.New("git wrote too much")
		}
		l.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return l.buf.Write(p)
}
