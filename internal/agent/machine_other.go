//go:build !darwin

package agent

import "github.com/htcondor/htc-fleet/api"

// describePlatform adds nothing on Linux, where describeMachine reads it all.
func describePlatform(*api.Machine) {}
