// Command htc-release makes and checks signed releases.
//
// A release is written as a directory: release.json, in which a file's
// "template", "seccomp" or "apparmor" may be "@name" to take its content from
// that file beside it.
package main

import (
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/release"
)

const usage = `Usage:
  htc-release keygen KEYFILE                          make a signing key, and KEYFILE.pub beside it
  htc-release check DIR                               report whether a release is well formed
  htc-release sign -key KEYFILE DIR                   print the signed release
  htc-release render [-set name=value]... DIR         print the release with values filled in
  htc-release verify -pub PUBFILE FILE                check a signed release and print it

  htc-release sign-update -key KEYFILE -version VERSION -epoch N [-packages PKGDIR] DIR
                                                      print the signed update for the
                                                      htc-zygote-OS-ARCH builds in DIR, and
                                                      the sums of the htc-zygote packages
                                                      and the Mac package of VERSION in
                                                      PKGDIR
  htc-release verify-update -pub PUBFILE FILE         check a signed update and print it

A KEYFILE of "-" is read from standard input.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "htc-release:", err)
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
	keyFile := fs.String("key", "", "")
	pub := fs.String("pub", "", "")
	version := fs.String("version", "", "")
	epoch := fs.Int("epoch", -1, "")
	packages := fs.String("packages", "", "")
	values := map[string]string{}
	fs.Func("set", "", func(s string) error {
		name, value, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("want name=value")
		}
		values[name] = value
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("want one argument")
	}
	arg := fs.Arg(0)
	switch args[0] {
	case "keygen":
		return keygen(arg)
	case "check":
		r, err := load(arg)
		if err != nil {
			return err
		}
		return r.Validate()
	case "sign":
		r, err := load(arg)
		if err != nil {
			return err
		}
		key, err := readKey(*keyFile)
		if err != nil {
			return err
		}
		e, err := release.Sign(r, key)
		if err != nil {
			return err
		}
		return printJSON(e)
	case "render":
		r, err := load(arg)
		if err != nil {
			return err
		}
		out, err := r.Render(values)
		if err != nil {
			return err
		}
		return printJSON(out)
	case "verify":
		e, keys, err := readEnvelope(arg, *pub)
		if err != nil {
			return err
		}
		r, err := release.Open(e, keys)
		if err != nil {
			return err
		}
		return printJSON(r)
	case "sign-update":
		u, err := newUpdate(arg, *version, *epoch)
		if err != nil {
			return err
		}
		var sums map[string]string
		if *packages != "" {
			if sums, err = packageSums(*packages, *version); err != nil {
				return err
			}
		}
		key, err := readKey(*keyFile)
		if err != nil {
			return err
		}
		f, err := release.SignUpdateFile(u, sums, key)
		if err != nil {
			return err
		}
		return printJSON(f)
	case "verify-update":
		e, keys, err := readEnvelope(arg, *pub)
		if err != nil {
			return err
		}
		f := &release.UpdateFile{Envelope: *e}
		if err := readJSON(arg, f); err != nil {
			return err
		}
		u, err := release.OpenUpdate(&f.Envelope, keys)
		if err != nil {
			return err
		}
		l, err := release.OpenPackages(f, keys)
		if err != nil {
			return err
		}
		out := struct {
			*release.Update
			Packages map[string]string `json:"packages,omitempty"`
		}{Update: u}
		if l != nil {
			out.Packages = l.Packages
		}
		return printJSON(out)
	}
	fs.Usage()
	return fmt.Errorf("unknown command %q", args[0])
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func keygen(path string) error {
	key, err := release.GenerateKey()
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der}), f.Close()); err != nil {
		return err
	}
	pub := key.PublicKey()
	if err := os.WriteFile(path+".pub", []byte(release.FormatPublicKey(pub)+"\n"), 0o644); err != nil { //nolint:gosec // public
		return err
	}
	fmt.Println("SHA-256", release.Fingerprint(pub))
	return nil
}

func readKey(path string) (*mldsa.PrivateKey, error) {
	if path == "" {
		return nil, errors.New("-key is required")
	}
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s is not a PEM file", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an ML-DSA key", path)
	}
	return key, nil
}

func readEnvelope(path, pub string) (*release.Envelope, []*mldsa.PublicKey, error) {
	text, err := os.ReadFile(pub)
	if err != nil {
		return nil, nil, fmt.Errorf("-pub: %w", err)
	}
	key, err := release.ParsePublicKey(string(text))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", pub, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var e release.Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return &e, []*mldsa.PublicKey{key}, nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// packageSums returns the SHA-256 of each package of htc-zygote in dir, which
// must all be of the version that packaging/version.sh makes of version, and
// of the Mac package of version if it is there. Other files are left out.
func packageSums(dir, version string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	want := builds.PackageVersion(version)
	sums := map[string]string{}
	linux := 0
	for _, e := range entries {
		p := builds.ParsePackageName(e.Name())
		switch {
		case e.Name() == release.MacPackage(version):
		case p == nil:
			continue
		case p.Version != want:
			return nil, fmt.Errorf("%s is not of version %s (%s)", e.Name(), want, version)
		default:
			linux++
		}
		if !e.Type().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", e.Name())
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		sums[e.Name()] = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	if linux == 0 {
		return nil, fmt.Errorf("there is no package of htc-zygote in %s", dir)
	}
	return sums, nil
}

// newUpdate describes the builds in dir, which are named htc-zygote-OS-ARCH.
func newUpdate(dir, version string, epoch int) (*release.Update, error) {
	if epoch < 0 {
		return nil, errors.New("-epoch is required")
	}
	const prefix = "htc-zygote-"
	names, err := filepath.Glob(filepath.Join(dir, prefix+"*"))
	if err != nil {
		return nil, err
	}
	u := &release.Update{Format: release.Format, Version: version, Epoch: epoch, Builds: map[string]string{}}
	for _, name := range names {
		goos, arch, ok := strings.Cut(strings.TrimPrefix(filepath.Base(name), prefix), "-")
		if !ok {
			return nil, fmt.Errorf("%s is not named htc-zygote-OS-ARCH", name)
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		u.Builds[goos+"/"+arch] = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	return u, u.Validate()
}

// load reads a release directory, taking "@name" content from its files.
func load(dir string) (*release.Release, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile("release.json")
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var r release.Release
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, "release.json"), err)
	}
	include := func(s *string) error {
		name, ok := strings.CutPrefix(*s, "@")
		if !ok {
			return nil
		}
		content, err := root.ReadFile(name)
		*s = string(content)
		return err
	}
	for i := range r.Components {
		c := &r.Components[i]
		if err := errors.Join(include(&c.Seccomp), include(&c.AppArmor)); err != nil {
			return nil, err
		}
		for j := range c.Files {
			if err := include(&c.Files[j].Template); err != nil {
				return nil, err
			}
		}
	}
	return &r, nil
}
