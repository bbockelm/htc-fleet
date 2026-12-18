package config

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// durationRE is a Go duration with a unit on every number and no sign: 8h,
// 90s, 1h30m, 1.5h. A bare number, which HTCondor would read as seconds, is
// not one.
var durationRE = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?(h|m|s|ms|us|µs|ns))+$`)

// ParseDuration reads a time as a Go duration, such as 8h or 90s. It must be
// positive and have a unit.
func ParseDuration(s string) (time.Duration, error) {
	if !durationRE.MatchString(s) {
		return 0, fmt.Errorf("%q is not a duration such as 90s, 15m or 8h", s)
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, errors.New("a duration must be more than 0")
	}
	return d, nil
}

// FormatDuration writes d as ParseDuration reads it, in the largest unit of
// which it is a whole number.
func FormatDuration(d time.Duration) string {
	for _, u := range []struct {
		d    time.Duration
		unit string
	}{{time.Hour, "h"}, {time.Minute, "m"}, {time.Second, "s"}, {time.Millisecond, "ms"}} {
		if d%u.d == 0 {
			return strconv.FormatInt(int64(d/u.d), 10) + u.unit
		}
	}
	return d.String()
}
