// Package guard holds the rules by which the guard watches a job: which
// processes are the job's, how much memory they hold, and when they must go.
package guard

import (
	"cmp"
	"slices"
	"time"
)

// Proc is one process of the machine.
type Proc struct {
	PID, Parent, UID int
	Started          uint64 // tells two processes with one number apart
	Footprint        uint64 // bytes the process has dirtied, GPU buffers included
	Resident         uint64 // bytes of it in memory, mapped files included
}

// Memory is what a process keeps the machine from using. Neither number will
// do alone: model weights that are mapped from a file are not in the footprint,
// and compressed pages are not resident.
func (p Proc) Memory() uint64 { return max(p.Footprint, p.Resident) }

// Family finds a job's processes. With an account of their own they are all the
// account's processes. Without one they are the descendants of the first
// process, also after their parents are gone.
type Family struct {
	UID   int // the account, if not 0
	known map[int]uint64
}

// Adopt makes p the first process of a new family.
func (f *Family) Adopt(p Proc) { f.known = map[int]uint64{p.PID: p.Started} }

// Members returns those of all that belong to the job.
func (f *Family) Members(all []Proc) []Proc {
	var members []Proc
	if f.UID != 0 {
		for _, p := range all {
			if p.UID == f.UID {
				members = append(members, p)
			}
		}
		return members
	}
	alive := map[int]uint64{}
	for _, p := range all {
		if started, ok := f.known[p.PID]; ok && started == p.Started {
			alive[p.PID] = p.Started
		}
	}
	// A child may be listed before its parent, so go round until nothing is added.
	for grown := true; grown; {
		grown = false
		for _, p := range all {
			_, parent := alive[p.Parent]
			if _, seen := alive[p.PID]; parent && !seen {
				alive[p.PID], grown = p.Started, true
			}
		}
	}
	f.known = alive
	for _, p := range all {
		if _, ok := alive[p.PID]; ok {
			members = append(members, p)
		}
	}
	return members
}

// Limits are the guard's own; HTCondor's policy normally acts first.
type Limits struct {
	MemoryBytes uint64        // for the whole job; 0 for no limit
	Leave       time.Duration // how long a job may stay once the owner is back
}

// Seen is what the guard knows at one moment.
type Seen struct {
	Now       time.Time
	Members   []Proc
	OwnerBack time.Time // when the owner came back; zero while away
	Critical  bool      // the system itself says that memory has run out
}

// Verdict says why the job's processes must be killed now, or "".
func (l Limits) Verdict(s Seen) string {
	if len(s.Members) == 0 {
		return ""
	}
	var sum uint64
	for _, p := range s.Members {
		sum += p.Memory()
	}
	switch {
	case s.Critical:
		return "the machine is out of memory"
	case l.MemoryBytes > 0 && sum > l.MemoryBytes:
		return "the job is over its memory limit"
	case !s.OwnerBack.IsZero() && s.Now.Sub(s.OwnerBack) >= l.Leave:
		return "the owner is back and the job has not left"
	}
	return ""
}

// PIDs lists the members, newest first, so that a parent does not see its
// children die and start others.
func PIDs(members []Proc) []int {
	members = slices.Clone(members)
	slices.SortFunc(members, func(a, b Proc) int { return cmp.Compare(b.Started, a.Started) })
	out := make([]int, len(members))
	for i, p := range members {
		out[i] = p.PID
	}
	return out
}
