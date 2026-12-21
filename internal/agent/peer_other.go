//go:build !darwin && !linux

package agent

import "errors"

func peerUID(int) (int, error) { return -1, errors.New("peer credentials are not supported") }

// ConsoleUser is the user logged in at the screen; there is none here.
func ConsoleUser() (int, error) { return -1, errors.New("no console user") }
