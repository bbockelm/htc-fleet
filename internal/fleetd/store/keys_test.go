package store

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/seal"
	"github.com/htcondor/htc-fleet/internal/fleetd/secret"
)

func signingKey(t *testing.T, id string) seal.SigningKey {
	t.Helper()
	m := make([]byte, 64)
	if _, err := rand.Read(m); err != nil {
		t.Fatal(err)
	}
	return seal.SigningKey{ID: id, Material: m}
}

func kekFile(t *testing.T) (path string, key []byte) {
	t.Helper()
	key = make([]byte, seal.KeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "kek")
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, key
}

// keyed is one database, opened again at each start.
type keyed struct {
	t    *testing.T
	path string
	s    *Store
	id   string // a session made before the last start
}

func newKeyed(t *testing.T) *keyed {
	k := &keyed{t: t, path: filepath.Join(t.TempDir(), "k.db")}
	t.Cleanup(func() {
		if k.s != nil {
			_ = k.s.Close()
		}
	})
	return k
}

func (k *keyed) open() {
	k.t.Helper()
	if k.s != nil {
		if err := k.s.Close(); err != nil {
			k.t.Fatal(err)
		}
	}
	var err error
	if k.s, err = Open(k.path, nil); err != nil {
		k.t.Fatal(err)
	}
}

// start is one start of the service, which must succeed.
func (k *keyed) start(file string, keys ...seal.SigningKey) *KeySetup {
	k.t.Helper()
	k.open()
	setup, err := k.s.UseKeys(k.t.Context(), file, keys)
	if err != nil {
		k.t.Fatalf("file %q, keys %v: %v", file, keyNames(keys), err)
	}
	return setup
}

// refused is a start that must be refused, and changes nothing.
func (k *keyed) refused(file string, keys ...seal.SigningKey) error {
	k.t.Helper()
	k.open()
	before := k.count("db_kek_wraps") + k.count("kek_metadata") + k.count("kek_check")
	_, err := k.s.UseKeys(k.t.Context(), file, keys)
	if err == nil {
		k.t.Fatalf("file %q, keys %v: started", file, keyNames(keys))
	}
	if after := k.count("db_kek_wraps") + k.count("kek_metadata") + k.count("kek_check"); after != before {
		k.t.Errorf("a refused start changed the stored keys")
	}
	return err
}

// refuse is refused, when what it says does not matter.
func (k *keyed) refuse(file string, keys ...seal.SigningKey) {
	k.t.Helper()
	_ = k.refused(file, keys...)
}

func (k *keyed) count(table string) int {
	k.t.Helper()
	var n int
	if err := k.s.db.QueryRowContext(k.t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil { //nolint:gosec // tests' names
		k.t.Fatal(err)
	}
	return n
}

// remember makes a session to read after the next start.
func (k *keyed) remember() {
	k.t.Helper()
	var err error
	if k.id, err = k.s.CreateSession(k.t.Context(), Actor{Principal: "i,olive", Name: "Olive"}, []string{"members"},
		Sent{Groups: []string{"members", "lab"}}); err != nil {
		k.t.Fatal(err)
	}
}

// recalls says whether the remembered session is readable.
func (k *keyed) recalls() {
	k.t.Helper()
	sess, err := k.s.Session(k.t.Context(), k.id, time.Hour, time.Hour)
	if err != nil || sess.Principal != "i,olive" || !slices.Equal(sess.Groups, []string{"members"}) {
		k.t.Errorf("the session: %+v %v", sess, err)
	}
}

func (k *keyed) sealedSessions() bool {
	k.t.Helper()
	var n int
	if err := k.s.db.QueryRowContext(k.t.Context(), `SELECT COUNT(*) FROM sessions WHERE data_dek IS NULL`).Scan(&n); err != nil {
		k.t.Fatal(err)
	}
	return n == 0
}

// Signing keys and no file: a KEK is made once, kept under each key, and
// opened at the next start.
func TestKeysMadeAndOpened(t *testing.T) {
	k := newKeyed(t)
	pool, other := signingKey(t, "pool"), signingKey(t, "other")
	setup := k.start("", pool, other)
	if setup.Source != "signing_keys" || len(setup.WrappedUnder) != 0 || !slices.Equal(setup.Added, []string{"pool", "other"}) {
		t.Errorf("%+v", setup)
	}
	if k.count("db_kek_wraps") != 2 || k.count("kek_metadata") != 0 {
		t.Error("want a wrapping for each key, and no salt")
	}
	k.remember()
	setup = k.start("", pool, other)
	if setup.Source != "signing_keys" || len(setup.Added) != 0 || !slices.Equal(setup.WrappedUnder, []string{"other", "pool"}) {
		t.Errorf("%+v", setup)
	}
	k.recalls()
	if k.count("db_kek_wraps") != 2 {
		t.Error("a start added wrappings")
	}
}

// A key that appears gets a wrapping, after which the old one may go.
func TestKeysRotated(t *testing.T) {
	k := newKeyed(t)
	oldKey, newKey := signingKey(t, "old"), signingKey(t, "new")
	k.start("", oldKey)
	k.remember()
	if setup := k.start("", oldKey, newKey); !slices.Equal(setup.Added, []string{"new"}) {
		t.Errorf("%+v", setup)
	}
	k.recalls()
	k.start("", newKey)
	k.recalls()
	if k.count("db_kek_wraps") != 2 {
		t.Error("want 2 wrappings")
	}
}

// A key is known by what it is, so a renamed file opens its own wrapping and
// does not get another.
func TestKeysRenamed(t *testing.T) {
	k := newKeyed(t)
	key := signingKey(t, "pool")
	k.start("", key)
	k.remember()
	k.start("", seal.SigningKey{ID: "renamed", Material: key.Material})
	k.recalls()
	if k.count("db_kek_wraps") != 1 {
		t.Error("a renamed key got a second wrapping")
	}
}

// When no available key opens the KEK, the service does not start, and
// says which keys would.
func TestKeysRefusedWhenNoneOpens(t *testing.T) {
	k := newKeyed(t)
	stored := signingKey(t, "stored")
	k.start("", stored)
	k.remember()
	err := k.refused("", signingKey(t, "stored"), signingKey(t, "stranger"))
	for _, want := range []string{"stored", "stranger", "refusing", "DELETE FROM db_kek_wraps"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	// Nor with no keys at all.
	k.refuse("")
	k.start("", stored)
	k.recalls()
}

// With neither a file nor a key, nothing is encrypted. Once a key is there,
// what was stored before is encrypted.
func TestKeysNoneIsPlain(t *testing.T) {
	k := newKeyed(t)
	if setup := k.start(""); setup.Source != "" {
		t.Errorf("%+v", setup)
	}
	k.remember()
	if k.count("db_kek_wraps") != 0 || k.count("kek_metadata") != 0 || k.sealedSessions() {
		t.Error("something was encrypted")
	}
	k.recalls()
	setup := k.start("", signingKey(t, "pool"))
	if setup.Sealed != 1 || !k.sealedSessions() {
		t.Errorf("%+v", setup)
	}
	k.recalls()
}

// A KEK file and no signing keys: the KEK is derived from the file and the
// salt, and kept nowhere.
func TestKeysFromFile(t *testing.T) {
	k := newKeyed(t)
	path, key := kekFile(t)
	if setup := k.start(path); setup.Source != "file" {
		t.Errorf("%+v", setup)
	}
	k.remember()
	if k.count("db_kek_wraps") != 0 || k.count("kek_metadata") != 1 {
		t.Error("want a salt and no wrappings")
	}
	// The derivation is what the package documents.
	salt, err := readSalt(t.Context(), k.s.db)
	if err != nil {
		t.Fatal(err)
	}
	kek, err := seal.DeriveKEK(key, salt)
	if err != nil {
		t.Fatal(err)
	}
	byHand, err := seal.New(kek)
	if err != nil {
		t.Fatal(err)
	}
	var data, dek []byte
	var created int64
	hash := secret.Hash(k.id)
	if err := k.s.db.QueryRowContext(t.Context(), `SELECT created_at, data, data_dek FROM sessions WHERE id_hash = ?`, hash).
		Scan(&created, &data, &dek); err != nil {
		t.Fatal(err)
	}
	if _, err := byHand.Open(data, dek, sealContext("sessions", hash, created)); err != nil {
		t.Error(err)
	}
	k.start(path)
	k.recalls()
}

// A database encrypted with a file, started once with the file and a signing
// key, opens with the key alone. What is kept is the derived KEK, never the
// file's.
func TestKeysFromFileToSigningKeys(t *testing.T) {
	k := newKeyed(t)
	path, key := kekFile(t)
	pool := signingKey(t, "pool")
	k.start(path)
	k.remember()
	if setup := k.start(path, pool); setup.Source != "file" || !slices.Equal(setup.Added, []string{"pool"}) {
		t.Errorf("%+v", setup)
	}
	wraps, err := readWraps(t.Context(), k.s.db)
	if err != nil {
		t.Fatal(err)
	}
	kept, _, err := seal.UnwrapKEK(wraps, []seal.SigningKey{pool})
	if err != nil {
		t.Fatal(err)
	}
	salt, _ := readSalt(t.Context(), k.s.db)
	derived, _ := seal.DeriveKEK(key, salt)
	if !bytes.Equal(kept, derived) || bytes.Equal(kept, key) {
		t.Error("the kept KEK is not the derived one")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if setup := k.start("", pool); setup.Source != "signing_keys" {
		t.Errorf("%+v", setup)
	}
	k.recalls()
	k.start("", pool, signingKey(t, "next"))
	if k.count("db_kek_wraps") != 2 {
		t.Error("a new key got no wrapping")
	}
}

// A database encrypted with a file and kept under no key does not start
// without the file, with keys or without.
func TestKeysFileRequiredUntilKept(t *testing.T) {
	k := newKeyed(t)
	path, _ := kekFile(t)
	k.start(path)
	k.remember()
	if err := k.refused("", signingKey(t, "pool")); !strings.Contains(err.Error(), "database.kek_file") {
		t.Errorf("%v", err)
	}
	// The errors name the settings as the configuration does.
	k.open()
	k.s.Settings = KeySettings{KEKFile: "FLEETD_DATABASE_KEK_FILE"}
	if _, err := k.s.UseKeys(t.Context(), "", []seal.SigningKey{signingKey(t, "pool")}); err == nil ||
		!strings.Contains(err.Error(), "Set FLEETD_DATABASE_KEK_FILE to") || strings.Contains(err.Error(), "database.kek_file") {
		t.Errorf("%v", err)
	}
	k.refuse("")
	k.refuse(filepath.Join(t.TempDir(), "gone"))
	k.start(path)
	k.recalls()
}

// A KEK made under the signing keys cannot come from a file named later.
func TestKeysFileAfterSigningKeysRefused(t *testing.T) {
	k := newKeyed(t)
	pool := signingKey(t, "pool")
	k.start("", pool)
	k.remember()
	path, _ := kekFile(t)
	k.refuse(path, pool)
	k.refuse(path)
	k.start("", pool)
	k.recalls()
}

// A file that gives another KEK than the signing keys hold is refused.
func TestKeysOtherFileRefused(t *testing.T) {
	k := newKeyed(t)
	path, _ := kekFile(t)
	pool := signingKey(t, "pool")
	k.start(path, pool)
	k.remember()
	other, _ := kekFile(t)
	if err := k.refused(other, pool); !strings.Contains(err.Error(), "does not give the KEK") {
		t.Errorf("%v", err)
	}
	k.start(path, pool)
	k.recalls()
}

// Rows encrypted under a KEK that the database no longer holds keep a new one
// from being made.
func TestKeysLostKEKRefused(t *testing.T) {
	k := newKeyed(t)
	k.start("", signingKey(t, "pool"))
	k.remember()
	if _, err := k.s.db.ExecContext(t.Context(), `DELETE FROM db_kek_wraps`); err != nil {
		t.Fatal(err)
	}
	k.refuse("", signingKey(t, "pool"))
	path, _ := kekFile(t)
	k.refuse(path)
	k.refuse("")
	// What the message says to do works.
	if _, err := k.s.db.ExecContext(t.Context(), resetSQL); err != nil {
		t.Fatal(err)
	}
	k.start("", signingKey(t, "pool"))
}

// What is secret about a session is not in the database in the clear, and a
// sealed row opens only where it was stored.
func TestSessionsSealed(t *testing.T) {
	k := newKeyed(t)
	k.start("", signingKey(t, "pool"))
	k.remember()
	sess, err := k.s.Session(t.Context(), k.id, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := k.s.db.QueryContext(t.Context(), `SELECT * FROM sessions`)
	if err != nil {
		t.Fatal(err)
	}
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			var b []byte
			switch v := v.(type) {
			case []byte:
				b = v
			case string:
				b = []byte(v)
			}
			for _, secretText := range []string{"olive", "Olive", "members", "lab", sess.CSRF, k.id} {
				if bytes.Contains(b, []byte(secretText)) {
					t.Errorf("%s holds %q", cols[i], secretText)
				}
			}
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}

	// Another session's row, under this one's id, is no session.
	other, err := k.s.CreateSession(t.Context(), Actor{Principal: "i,stan", Name: "Stan"}, []string{"staff"}, Sent{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.db.ExecContext(t.Context(), `UPDATE sessions SET data = (SELECT data FROM sessions WHERE id_hash = ?1),
		data_dek = (SELECT data_dek FROM sessions WHERE id_hash = ?1) WHERE id_hash = ?2`, secret.Hash(other), secret.Hash(k.id)); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.Session(t.Context(), k.id, time.Hour, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("a moved row: %v", err)
	}
	if k.count("sessions") != 1 {
		t.Error("the row that does not open was kept")
	}
	// Nor is a row in the clear, once there is a key.
	if _, err := k.s.db.ExecContext(t.Context(), `INSERT INTO sessions (id_hash, created_at, seen_at, data) VALUES (?, ?, ?, ?)`,
		secret.Hash("plain"), time.Now().UnixMilli(), time.Now().UnixMilli(), []byte(`{"principal":"i,stan","groups":["staff"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.Session(t.Context(), "plain", time.Hour, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("a plain row: %v", err)
	}
	// A changed one neither.
	if _, err := k.s.db.ExecContext(t.Context(), `UPDATE sessions SET data = data || x'00' WHERE id_hash = ?`, secret.Hash(other)); err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.SessionSent(t.Context(), other); !errors.Is(err, ErrNotFound) {
		t.Errorf("a changed row: %v", err)
	}
}

func TestLogins(t *testing.T) {
	for _, keys := range [][]seal.SigningKey{nil, {signingKey(t, "pool")}} {
		x := openTimed(t)
		if _, err := x.UseKeys(t.Context(), "", keys); err != nil {
			t.Fatal(err)
		}
		ctx, life := t.Context(), 10*time.Minute
		noErr(t, x.SaveLogin(ctx, "state-1", Login{Verifier: "v1", Next: "/hosts"}, life, 3))
		if l, err := x.TakeLogin(ctx, "state-1", life); err != nil || l.Verifier != "v1" || l.Next != "/hosts" {
			t.Errorf("%+v %v", l, err)
		}
		// Once.
		if _, err := x.TakeLogin(ctx, "state-1", life); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}
		// Not after its life.
		noErr(t, x.SaveLogin(ctx, "state-2", Login{Verifier: "v2"}, life, 3))
		x.at = x.at.Add(life + time.Second)
		if _, err := x.TakeLogin(ctx, "state-2", life); !errors.Is(err, ErrNotFound) {
			t.Error(err)
		}
		// The oldest go when there are too many.
		for i := range 4 {
			x.at = x.at.Add(time.Second)
			noErr(t, x.SaveLogin(ctx, "s"+string(rune('a'+i)), Login{Verifier: "v"}, life, 3))
		}
		if _, err := x.TakeLogin(ctx, "sa", life); !errors.Is(err, ErrNotFound) {
			t.Error("the oldest was kept")
		}
		for _, s := range []string{"sb", "sc", "sd"} {
			if _, err := x.TakeLogin(ctx, s, life); err != nil {
				t.Errorf("%s: %v", s, err)
			}
		}
		// The state is not stored, nor, with a key, the verifier.
		noErr(t, x.SaveLogin(ctx, "state-3", Login{Verifier: "verifier-3", Next: "/next-3"}, life, 3))
		var hash string
		var data []byte
		if err := x.db.QueryRowContext(ctx, `SELECT state_hash, data FROM logins`).Scan(&hash, &data); err != nil {
			t.Fatal(err)
		}
		if hash != secret.Hash("state-3") || bytes.Contains(data, []byte("verifier-3")) != (keys == nil) {
			t.Errorf("keys %d: %s %q", len(keys), hash, data)
		}
		// Pruned after their life.
		x.at = x.at.Add(life + time.Second)
		noErr(t, x.Prune(ctx, Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour,
			Trail: time.Hour, People: time.Hour, Login: life}))
		var n int
		if err := x.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logins`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d %v", n, err)
		}
	}
}

func TestSecrets(t *testing.T) {
	k := newKeyed(t)
	k.start("")
	if _, err := k.s.Secret(t.Context(), "oauth", 32, func() ([]byte, error) { return nil, nil }); !errors.Is(err, ErrNoKey) {
		t.Errorf("without a key: %v", err)
	}
	pool := signingKey(t, "pool")
	k.start("", pool)
	previous := bytes.Repeat([]byte{7}, 32)
	got, err := k.s.Secret(t.Context(), "oauth", 32, func() ([]byte, error) { return previous, nil })
	if err != nil || !bytes.Equal(got, previous) {
		t.Fatalf("%x %v", got, err)
	}
	var data []byte
	if err := k.s.db.QueryRowContext(t.Context(), `SELECT data FROM secrets WHERE name = 'oauth'`).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, previous) {
		t.Error("the secret is stored in the clear")
	}
	// Kept, and previous is asked no more.
	k.start("", pool)
	got, err = k.s.Secret(t.Context(), "oauth", 32, func() ([]byte, error) { return nil, errors.New("asked") })
	if err != nil || !bytes.Equal(got, previous) {
		t.Errorf("%x %v", got, err)
	}
	// Made when there is no previous one, and of the size asked for.
	made, err := k.s.Secret(t.Context(), "other", 32, func() ([]byte, error) { return nil, nil })
	if err != nil || len(made) != 32 || bytes.Equal(made, previous) {
		t.Errorf("%x %v", made, err)
	}
	if _, err := k.s.Secret(t.Context(), "short", 32, func() ([]byte, error) { return []byte("x"), nil }); err == nil {
		t.Error("a secret of the wrong size was kept")
	}
	// A secret encrypted under a lost KEK keeps a new one from being made.
	if _, err := k.s.db.ExecContext(t.Context(), `DELETE FROM db_kek_wraps`); err != nil {
		t.Fatal(err)
	}
	if err := k.refused("", pool); !strings.Contains(err.Error(), "secrets") {
		t.Errorf("%v", err)
	}
}

func TestBlobs(t *testing.T) {
	k := newKeyed(t)
	k.start("")
	none := func() ([]byte, error) { return nil, nil }
	asked := func() ([]byte, error) { return nil, errors.New("asked") }
	if _, err := k.s.Blob(t.Context(), "key", none, none); !errors.Is(err, ErrNoKey) {
		t.Errorf("without a key: %v", err)
	}
	pool := signingKey(t, "pool")
	k.start("", pool)
	made := []byte("a key of any length")
	got, err := k.s.Blob(t.Context(), "key", none, func() ([]byte, error) { return made, nil })
	if err != nil || !bytes.Equal(got, made) {
		t.Fatalf("%q %v", got, err)
	}
	var data []byte
	if err := k.s.db.QueryRowContext(t.Context(), `SELECT data FROM secrets WHERE name = 'key'`).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, made) {
		t.Error("the secret is stored in the clear")
	}
	// Kept, and neither is asked again.
	k.start("", pool)
	if got, err = k.s.Blob(t.Context(), "key", asked, asked); err != nil || !bytes.Equal(got, made) {
		t.Errorf("%q %v", got, err)
	}
	// The previous one comes first, and nothing is made.
	if got, err = k.s.Blob(t.Context(), "moved", func() ([]byte, error) { return []byte("from a file"), nil }, asked); err != nil ||
		string(got) != "from a file" {
		t.Errorf("%q %v", got, err)
	}
	// One made while another was being made is the one kept.
	got, err = k.s.Blob(t.Context(), "raced", none, func() ([]byte, error) {
		if _, err := k.s.Blob(t.Context(), "raced", none, func() ([]byte, error) { return []byte("first"), nil }); err != nil {
			return nil, err
		}
		return []byte("second"), nil
	})
	if err != nil || string(got) != "first" {
		t.Errorf("%q %v", got, err)
	}
	if _, err := k.s.Blob(t.Context(), "empty", none, none); err == nil {
		t.Error("an empty secret was kept")
	}
	if _, err := k.s.Blob(t.Context(), "failed", none, asked); err == nil || err.Error() != "asked" {
		t.Errorf("%v", err)
	}
}

// A KEK file that is not the one the database was encrypted with is refused,
// also when no signing key could tell, and also when a new key would be
// given the wrong KEK.
func TestKeysWrongFileRefused(t *testing.T) {
	k := newKeyed(t)
	path, _ := kekFile(t)
	k.start(path)
	k.remember()
	other, _ := kekFile(t)
	if err := k.refused(other); !strings.Contains(err.Error(), "key check") || !strings.Contains(err.Error(), other) {
		t.Errorf("%v", err)
	}
	k.refuse(other, signingKey(t, "new"))
	if k.count("db_kek_wraps") != 0 {
		t.Error("the wrong KEK was kept under a new key")
	}
	pool := signingKey(t, "pool")
	k.start(path, pool)
	k.recalls()
	k.start("", pool)
	k.recalls()
}

// A database with a KEK and no key check, or with a wrapping of a version
// before there were versions, was made by a version that was never released,
// and is refused, with the right key too, until it is reset.
func TestKeysEarlierFormatRefused(t *testing.T) {
	for name, change := range map[string]string{
		"no check, file":         `DELETE FROM kek_check`,
		"no check, signing keys": `DELETE FROM kek_check`,
		"unversioned wrapping":   `UPDATE db_kek_wraps SET version = 0`,
	} {
		k := newKeyed(t)
		path, _ := kekFile(t)
		pool := signingKey(t, "pool")
		file := ""
		if name == "no check, file" {
			file = path
		}
		k.start(file, pool)
		k.remember()
		if _, err := k.s.db.ExecContext(t.Context(), change); err != nil {
			t.Fatal(err)
		}
		err := k.refused(file, pool)
		if !strings.Contains(err.Error(), "refusing to start") || !strings.Contains(err.Error(), resetSQL) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := k.s.db.ExecContext(t.Context(), resetSQL); err != nil {
			t.Fatal(err)
		}
		k.start(file, pool)
	}
}

// Rows that are not encrypted are deleted at a start that does not make the
// KEK, not encrypted.
func TestKeysPlainRowsDropped(t *testing.T) {
	k := newKeyed(t)
	pool := signingKey(t, "pool")
	k.start("", pool)
	k.remember()
	now := time.Now().UnixMilli()
	if _, err := k.s.db.ExecContext(t.Context(), `INSERT INTO sessions (id_hash, created_at, seen_at, data) VALUES (?, ?, ?, ?);
		INSERT INTO logins (state_hash, created_at, data) VALUES (?, ?, ?)`,
		secret.Hash("plain"), now, now, []byte(`{"principal":"i,stan","groups":["staff"]}`),
		secret.Hash("plain-state"), now, []byte(`{"verifier":"v","next":"/"}`)); err != nil {
		t.Fatal(err)
	}
	if setup := k.start("", pool); setup.Sealed != 0 || setup.Dropped != 2 {
		t.Errorf("%+v", setup)
	}
	if _, err := k.s.Session(t.Context(), "plain", time.Hour, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	if _, err := k.s.TakeLogin(t.Context(), "plain-state", time.Hour); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	k.recalls()
}

// Two wrappings that hold different KEKs are refused.
func TestKeysTwoKEKsRefused(t *testing.T) {
	k := newKeyed(t)
	pool := signingKey(t, "pool")
	k.start("", pool)
	w, err := seal.WrapKEK(seal.NewKEK(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.s.db.ExecContext(t.Context(), `INSERT INTO db_kek_wraps (key_id, version, salt, nonce, wrapped, created_at) VALUES (?,1,?,?,?,0)`,
		w.KeyID, w.Salt, w.Nonce, w.Wrapped); err != nil {
		t.Fatal(err)
	}
	if err := k.refused("", pool); !strings.Contains(err.Error(), "two different KEKs") {
		t.Errorf("%v", err)
	}
}

// A row that is encrypted, read with no key, is an error, and is kept.
func TestSealedRowWithoutKey(t *testing.T) {
	k := newKeyed(t)
	k.start("", signingKey(t, "pool"))
	k.remember()
	if err := k.s.SaveLogin(t.Context(), "state", Login{Verifier: "v"}, time.Hour, 10); err != nil {
		t.Fatal(err)
	}
	k.open() // no UseKeys
	if _, err := k.s.Session(t.Context(), k.id, time.Hour, time.Hour); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	if _, err := k.s.TakeLogin(t.Context(), "state", time.Hour); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	if k.count("sessions") != 1 {
		t.Error("the session was deleted")
	}
}

// A sign-in's row opens only where it was made, unchanged and encrypted.
func TestLoginRowsRefused(t *testing.T) {
	k := newKeyed(t)
	k.start("", signingKey(t, "pool"))
	ctx := t.Context()
	save := func(state string) {
		t.Helper()
		if err := k.s.SaveLogin(ctx, state, Login{Verifier: "v-" + state, Next: "/"}, time.Hour, 100); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := k.s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Moved: b's row under a's state.
	save("a")
	save("b")
	exec(`UPDATE logins SET data = (SELECT data FROM logins WHERE state_hash = ?1), data_dek = (SELECT data_dek FROM logins WHERE state_hash = ?1)
		WHERE state_hash = ?2`, secret.Hash("b"), secret.Hash("a"))
	// Changed.
	save("c")
	exec(`UPDATE logins SET data = data || x'00' WHERE state_hash = ?`, secret.Hash("c"))
	// Made younger.
	save("d")
	exec(`UPDATE logins SET created_at = created_at + 1 WHERE state_hash = ?`, secret.Hash("d"))
	// In the clear.
	exec(`INSERT INTO logins (state_hash, created_at, data) VALUES (?, ?, ?)`, secret.Hash("e"), time.Now().UnixMilli(), []byte(`{"verifier":"v","next":"/"}`))
	for _, st := range []string{"a", "c", "d", "e"} {
		if l, err := k.s.TakeLogin(ctx, st, time.Hour); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %+v %v", st, l, err)
		}
	}
	if l, err := k.s.TakeLogin(ctx, "b", time.Hour); err != nil || l.Verifier != "v-b" {
		t.Errorf("%+v %v", l, err)
	}
}

// Of two that take the same sign-in at once, one gets it.
func TestTakeLoginOnce(t *testing.T) {
	k := newKeyed(t)
	k.start("", signingKey(t, "pool"))
	if err := k.s.SaveLogin(t.Context(), "state", Login{Verifier: "v"}, time.Hour, 10); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	got := make(chan error, n)
	start := make(chan struct{})
	for range n {
		wg.Go(func() {
			<-start
			_, err := k.s.TakeLogin(t.Context(), "state", time.Hour)
			got <- err
		})
	}
	close(start)
	wg.Wait()
	close(got)
	ok := 0
	for err := range got {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, ErrNotFound):
			t.Error(err)
		}
	}
	if ok != 1 {
		t.Errorf("%d took it", ok)
	}
}
