//go:build !linux

package isolation

import (
	"context"
	"errors"
)

var errLinux = errors.New("isolation needs Linux")

// NFTables loads rules with nftables, on Linux only.
type NFTables struct {
	NetNS int
}

// Load fails: there is no nftables.
func (*NFTables) Load(*Rules) error { return errLinux }

// Has fails: there is no nftables.
func (*NFTables) Has(*Rules) (bool, error) { return false, errLinux }

// Remove fails: there is no nftables.
func (*NFTables) Remove([]string) error { return errLinux }

// ReadNetwork fails: there are no netlink routes.
func ReadNetwork(int) (Network, error) { return Network{}, errLinux }

// Watcher follows nothing here.
type Watcher struct{}

// Watch fails: there is no netlink.
func Watch(context.Context, int) (*Watcher, error) { return nil, errLinux }

// Changes never gets news.
func (*Watcher) Changes() <-chan struct{} { return nil }

// Err is why it does not follow.
func (*Watcher) Err() error { return errLinux }

// Close does nothing.
func (*Watcher) Close() {}
