package wsl

import (
	"fmt"
	"strconv"
	"time"
)

// A Session is what the service knows of one Windows session with a user.
type Session struct {
	ID           uint32
	User         string
	Locked       bool
	Disconnected bool
	// Input is when the session's helper last saw input, as it reported;
	// zero if it has not reported.
	Input time.Time
	// Reported is when the helper last reported.
	Reported time.Time
	// Arrived is when the service last saw the session log on, unlock or
	// connect, which counts as input.
	Arrived time.Time
}

// Owner is who is using the PC, as the link writes it to /run/htc-wsl/owner.
type Owner struct {
	// IdleSeconds is how long nobody has used the PC, or -1 if it cannot be
	// told, which counts as somebody using it now.
	IdleSeconds int
	Load        float64 // processors that Windows keeps busy outside the virtual machine; -1 if unknown
	OnBattery   bool    // only when battery power keeps jobs off
	Metered     bool    // the network is metered: no job starts
	Sessions    int
	Reason      string // why the owner counts as here, for the log; empty if away
}

// Silent is how long a session's helper may go without a report before the
// session counts as in use.
const Silent = 10 * time.Second

// Inputs are what the service saw besides the sessions.
type Inputs struct {
	Now      time.Time
	Boot     time.Time // input before the PC started does not count
	Sessions []Session
	Load     float64 // -1 if unknown
	Battery  bool    // running on battery power
	Metered  bool    // the network is metered
	Leaving  bool    // Windows is shutting down
}

// The flags of NLM_CONNECTION_COST, which INetworkCostManager.GetCost gives.
const (
	CostUnrestricted         = 0x1
	CostFixed                = 0x2
	CostVariable             = 0x4
	CostOverDataLimit        = 0x10000
	CostCongested            = 0x20000
	CostRoaming              = 0x40000
	CostApproachingDataLimit = 0x80000
)

// The values of WinRT's NetworkCostType.
const (
	CostTypeUnknown      = 0
	CostTypeUnrestricted = 1
	CostTypeFixed        = 2
	CostTypeVariable     = 3
)

// ConnectionCost is WinRT's ConnectionCost as NLM_CONNECTION_COST flags.
func ConnectionCost(kind uint32, roaming, overDataLimit, approachingDataLimit bool) uint32 {
	cost := map[uint32]uint32{CostTypeUnrestricted: CostUnrestricted, CostTypeFixed: CostFixed, CostTypeVariable: CostVariable}[kind]
	for _, f := range []struct {
		on   bool
		flag uint32
	}{{roaming, CostRoaming}, {overDataLimit, CostOverDataLimit}, {approachingDataLimit, CostApproachingDataLimit}} {
		if f.on {
			cost |= f.flag
		}
	}
	return cost
}

// MeteredCost says whether a connection of this cost is metered: it has a data
// plan or a limit, is near or over its limit, or roams. Unknown, 0, is not.
func MeteredCost(cost uint32) bool {
	return cost&(CostFixed|CostVariable|CostOverDataLimit|CostRoaming|CostApproachingDataLimit) != 0
}

// Decide works out the owner from what the service saw and the settings.
func Decide(in Inputs, s *Settings) Owner {
	o := Owner{Load: in.Load, Sessions: len(in.Sessions), IdleSeconds: int(in.Now.Sub(in.Boot) / time.Second)}
	here := func(why string) {
		o.IdleSeconds = 0
		if o.Reason == "" {
			o.Reason = why
		}
	}
	if o.IdleSeconds < 0 {
		o.IdleSeconds = 0
	}
	for _, ss := range in.Sessions {
		if !s.WhileLoggedIn {
			here(fmt.Sprintf("%s is signed in", name(ss)))
			continue
		}
		last := ss.Arrived
		if ss.Input.After(last) {
			last = ss.Input
		}
		if !ss.Locked && !ss.Disconnected && in.Now.Sub(ss.Reported) > Silent {
			here(fmt.Sprintf("the session of %s does not report its input", name(ss)))
			continue
		}
		if last.IsZero() {
			continue
		}
		idle := int(in.Now.Sub(last) / time.Second)
		if idle < 0 {
			idle = 0
		}
		if idle < o.IdleSeconds {
			o.IdleSeconds = idle
		}
	}
	if in.Leaving {
		here("Windows is shutting down")
	}
	if in.Battery && !s.OnBattery {
		o.OnBattery = true
	}
	o.Metered = in.Metered
	if o.Reason == "" && o.IdleSeconds < 60 {
		o.Reason = fmt.Sprintf("input %d s ago", o.IdleSeconds)
	}
	return o
}

func name(s Session) string {
	if s.User == "" {
		return "session " + strconv.FormatUint(uint64(s.ID), 10)
	}
	return s.User
}

// Report is the owner as the report that the link writes.
func (o Owner) Report() *Report {
	r := NewReport(KindOwner)
	if o.IdleSeconds < 0 {
		r.Set("OwnerIdleSeconds", "undefined")
	} else {
		r.Set("OwnerIdleSeconds", strconv.Itoa(o.IdleSeconds))
	}
	if o.Load < 0 {
		r.Set("OwnerLoad", "undefined")
	} else {
		r.Set("OwnerLoad", strconv.FormatFloat(o.Load, 'f', 2, 64))
	}
	r.Set("OwnerOnBattery", titleBool(o.OnBattery))
	r.Set("NetworkMetered", titleBool(o.Metered))
	r.Set("Sessions", strconv.Itoa(o.Sessions))
	return r
}
