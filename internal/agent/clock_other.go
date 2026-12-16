//go:build !linux

package agent

import "time"

var began = time.Now()

func sinceBoot() time.Duration { return time.Since(began) }
