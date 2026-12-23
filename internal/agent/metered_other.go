//go:build !linux

package agent

// defaultMetered is nil: only on Linux does the agent tell components whether
// the network is metered.
func (c *Config) defaultMetered() meteredSource { return nil }
