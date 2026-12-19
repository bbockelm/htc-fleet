//go:build !darwin

// Package acl reads access control lists.
package acl

// Check is for macOS, where an access control entry can let a user change
// what only root could by its mode.
func Check(string) error { return nil }
