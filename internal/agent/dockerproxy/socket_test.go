package dockerproxy

import (
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// What the component puts where its socket goes, as a link, is replaced
// and not followed.
func TestSocketIsMadeOutOfTheComponentsReach(t *testing.T) {
	root := shortDir(t)
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(filepath.Join(root, "docker.sock"), filepath.Join(root, "run"), slog.New(slog.DiscardHandler), nil)
	t.Cleanup(m.Close)
	sock := filepath.Join(m.Dir("ep"), SocketName)
	// The component's link comes once the socket is made, before its mode is
	// set.
	listenUnix = func(network string, addr *net.UnixAddr) (*net.UnixListener, error) {
		ln, err := net.ListenUnix(network, addr)
		if err == nil {
			_ = os.Remove(sock)
			if err := os.Symlink(target, sock); err != nil {
				t.Error(err)
			}
		}
		return ln, err
	}
	t.Cleanup(func() { listenUnix = net.ListenUnix })
	if _, err := m.Serve("ep", &Policy{Label: "a=b"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the link's target: %v %v", fi.Mode(), err)
	}
	if fi, err := os.Lstat(sock); err != nil || fi.Mode().Type() != fs.ModeSocket || fi.Mode().Perm() != 0o666 {
		t.Fatalf("the socket: %v %v", fi.Mode(), err)
	}
	c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}
