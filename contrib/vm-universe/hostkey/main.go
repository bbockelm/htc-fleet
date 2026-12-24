// Command hostkey makes an htc-zygote host key, or reads one, and prints its
// thumbprint, which is what a list of known machines in htc-fleetd takes.
//
//	go run ./contrib/vm-universe/hostkey host.key
//
// The key is the machine's identity in the fleet. Keep it as secret as a
// password.
package main

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: hostkey FILE")
		os.Exit(2)
	}
	thumbprint, err := run(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "hostkey:", err)
		os.Exit(1)
	}
	fmt.Println(thumbprint)
}

// run makes the key at path if there is none, and returns its thumbprint.
func run(path string) (string, error) {
	if err := makeKey(path); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	data, err := os.ReadFile(path) //nolint:gosec // the file the person names
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return "", fmt.Errorf("%s is not a PEM file", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != mldsa.MLDSA87() {
		return "", fmt.Errorf("%s is not an ML-DSA-87 key", path)
	}
	return api.KeyThumbprint(key.PublicKey()), nil
}

// makeKey writes a new key to path, as htc-zygote does, unless the file
// exists.
func makeKey(path string) error {
	key, err := release.GenerateKey()
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the file the person names
	if err != nil {
		return err
	}
	if err := pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}
