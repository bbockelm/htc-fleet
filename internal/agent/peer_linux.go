package agent

import (
	"errors"

	"golang.org/x/sys/unix"
)

// peerUID is the user ID of the process at the other end of a unix socket.
func peerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return -1, err
	}
	return int(cred.Uid), nil
}

// ConsoleUser is the user logged in at the screen. Linux has none that the
// console socket answers.
func ConsoleUser() (int, error) { return -1, errors.New("no console user") }
