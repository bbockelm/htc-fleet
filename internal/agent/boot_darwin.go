package agent

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// machineBoot is when the Mac started, in seconds.
func machineBoot() string {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return ""
	}
	return strconv.FormatInt(tv.Sec, 10)
}
