// Command htc-release makes and checks signed releases.
//
// A release is written as a directory: release.json, in which a file's
// "template", "seccomp" or "apparmor" may be "@name" to take its content from
// that file beside it.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bbockelm/htc-zygote/release"
)

const usage = `Usage:
  htc-release keygen KEYFILE                          make a signing key; print its public half
  htc-release check DIR                               report whether a release is well formed
  htc-release sign -key KEYFILE DIR                   print the signed release
  htc-release render [-set name=value]... DIR         print the release with values filled in
  htc-release verify -pub PUBLICKEY FILE              check a signed release and print it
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
		return print(e)
	case "render":
		r, err := load(arg)
		if err != nil {
			return err
		}
		out, err := r.Render(values)
		if err != nil {
			return err
		}
		return print(out)
	case "verify":
		key, err := base64.StdEncoding.DecodeString(*pub)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(arg)
		if err != nil {
			return err
		}
		var e release.Envelope
		if err := json.Unmarshal(data, &e); err != nil {
			return err
		}
		r, err := release.Open(&e, []ed25519.PublicKey{key})
		if err != nil {
			return err
		}
		return print(r)
	}
	fs.Usage()
	return fmt.Errorf("unknown command %q", args[0])
}

func print(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func keygen(path string) error {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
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
	fmt.Println(base64.StdEncoding.EncodeToString(pub))
	return nil
}

func readKey(path string) (ed25519.PrivateKey, error) {
	if path == "" {
		return nil, errors.New("-key is required")
	}
	data, err := os.ReadFile(path)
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
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an ed25519 key", path)
	}
	return key, nil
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
