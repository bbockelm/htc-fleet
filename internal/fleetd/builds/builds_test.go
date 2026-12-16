package builds

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-zygote/release"
)

func sum(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func write(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func update(t *testing.T, key *mldsa.PrivateKey, builds map[string]string) string {
	t.Helper()
	e, err := release.SignUpdate(&release.Update{Format: release.Format, Version: "v1", Builds: builds}, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The first place that has a build supplies everything.
func TestSources(t *testing.T) {
	pub, key := newKey(t)
	trusted := []*mldsa.PublicKey{pub}
	configured, packaged := t.TempDir(), t.TempDir()
	embedded := map[string][]byte{Prefix + "amd64": []byte("e-amd"), Prefix + "arm64": []byte("e-arm"),
		UpdateFile: []byte(update(t, key, map[string]string{"linux/amd64": sum("e-amd"), "linux/arm64": sum("e-arm")}))}
	s := newSet(embedded, configured, packaged)
	check := func(want map[string]string, updateError string) {
		t.Helper()
		all, err := s.All()
		if err != nil || len(all) != len(want) {
			t.Fatalf("%v %v", all, err)
		}
		for arch, body := range want {
			if all[arch] == nil || all[arch].SHA256 != sum(body) {
				t.Errorf("%s is %+v, want %q", arch, all[arch], body)
			}
		}
		u, err := s.Update(trusted)
		if updateError == "" && (err != nil || u == nil || u.Version != "v1") {
			t.Errorf("update: %+v %v", u, err)
		}
		if updateError != "" && (err == nil || !strings.Contains(err.Error(), updateError)) {
			t.Errorf("update: %v, want %q", err, updateError)
		}
	}
	check(map[string]string{"amd64": "e-amd", "arm64": "e-arm"}, "")
	write(t, packaged, Prefix+"arm64", "p-arm")
	check(map[string]string{"arm64": "p-arm"}, "there is no update.json")
	write(t, packaged, UpdateFile, string(embedded[UpdateFile]))
	check(map[string]string{"arm64": "p-arm"}, "not for exactly the builds")
	write(t, packaged, UpdateFile, update(t, key, map[string]string{"linux/arm64": sum("p-arm")}))
	check(map[string]string{"arm64": "p-arm"}, "")
	write(t, configured, UpdateFile, "ignored without a build")
	check(map[string]string{"arm64": "p-arm"}, "")
	write(t, configured, Prefix+"amd64", "c-amd")
	check(map[string]string{"amd64": "c-amd"}, "update.json: ")
	write(t, configured, UpdateFile, update(t, key, map[string]string{"linux/amd64": sum("c-amd"), "darwin/arm64": sum("c-amd")}))
	check(map[string]string{"amd64": "c-amd"}, "not for exactly the builds")
	// A file that is replaced is read again.
	write(t, configured, Prefix+"amd64", "c-amd, newer")
	check(map[string]string{"amd64": "c-amd, newer"}, "not for exactly the builds")

	none := newSet(nil, "", t.TempDir())
	if all, err := none.All(); err != nil || len(all) != 0 {
		t.Errorf("%v %v", all, err)
	}
	if u, err := none.Update(trusted); u != nil || err != nil {
		t.Errorf("%v %v", u, err)
	}
}

func TestNotAFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, Prefix+"arm64"), 0o700); err != nil {
		t.Fatal(err)
	}
	if all, err := newSet(nil, dir).All(); err == nil || len(all) != 0 {
		t.Errorf("%v %v", all, err)
	}
}

func newKey(t *testing.T) (*mldsa.PublicKey, *mldsa.PrivateKey) {
	t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey(), key
}
