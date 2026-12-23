package agent

import (
	"context"
	"fmt"

	"github.com/godbus/dbus/v5"
)

// NetworkManager's NMMetered: whether the connection of the default route is
// metered.
const (
	nmMeteredYes      = 1
	nmMeteredGuessYes = 3
)

// isMetered says whether a value of NetworkManager's Metered property means
// metered: yes, or a guess of yes, as for a phone's hotspot or a mobile
// broadband modem.
func isMetered(v uint32) bool { return v == nmMeteredYes || v == nmMeteredGuessYes }

// defaultMetered asks NetworkManager on the system bus, except in htc-wsl's
// distribution, where Windows says.
func (c *Config) defaultMetered() meteredSource {
	if c.wslDir != "" {
		return nil
	}
	return networkManagerMetered
}

// networkManagerMetered reads NetworkManager's Metered property. Without
// NetworkManager it fails.
func networkManagerMetered(ctx context.Context) (bool, error) {
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return false, fmt.Errorf("the system bus: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var v dbus.Variant
	err = conn.Object("org.freedesktop.NetworkManager", "/org/freedesktop/NetworkManager").
		CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.NetworkManager", "Metered").Store(&v)
	if err != nil {
		return false, fmt.Errorf("NetworkManager: %w", err)
	}
	n, ok := v.Value().(uint32)
	if !ok {
		return false, fmt.Errorf("NetworkManager: Metered is a %s", v.Signature())
	}
	return isMetered(n), nil
}
