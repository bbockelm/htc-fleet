//go:build !darwin

package agent

// machineBoot is empty: Linux has its boot ID.
func machineBoot() string { return "" }
