package agent

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// peerUID is the user ID of the process at the other end of a unix socket.
func peerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return -1, err
	}
	return int(cred.Uid), nil
}

// ConsoleUser is the user logged in at the screen, who owns /dev/console; 0
// at the login window.
func ConsoleUser() (int, error) {
	info, err := os.Stat("/dev/console")
	if err != nil {
		return -1, err
	}
	return int(info.Sys().(*syscall.Stat_t).Uid), nil
}
