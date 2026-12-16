//go:build darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// config is etc/htc-mac.json beside the directory that holds this program. The
// place is fixed so that a job cannot choose another through its environment.
type config struct {
	Execute string `json:"execute"`            // HTCondor's EXECUTE
	JobUser string `json:"job_user,omitempty"` // the account jobs run under; empty in a pool without root

	Software     string `json:"software,omitempty"` // programs that every job may read
	GPU          bool   `json:"gpu"`
	MemoryMB     int    `json:"memory_mb"` // for the job, GPU included
	MaxProcesses int    `json:"max_processes,omitempty"`
	Port         int    `json:"port,omitempty"`  // see sandbox.Options
	Proxy        int    `json:"proxy,omitempty"` // see sandbox.Options

	GuardSocket  string `json:"guard_socket"`
	OwnerFile    string `json:"owner_file"`              // the guard's report, for HTCondor
	IdleSeconds  int    `json:"idle_seconds"`            // how long the machine must be unused before a job starts
	LeaveSeconds int    `json:"leave_seconds"`           // how long a job has to leave before it is killed
	FreeDiskMB   int64  `json:"free_disk_mb,omitempty"`  // no job runs with less free disk than this
	SimulateIdle string `json:"simulate_idle,omitempty"` // for tests: a file with the seconds since the last input
}

func loadConfig() (*config, error) {
	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if program, err = filepath.EvalSymlinks(program); err != nil {
		return nil, err
	}
	name := filepath.Join(filepath.Dir(program), "..", "etc", "htc-mac.json")
	var us, it syscall.Stat_t
	if err := syscall.Stat(program, &us); err != nil {
		return nil, err
	}
	if err := syscall.Stat(name, &it); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if it.Uid != us.Uid || it.Mode&0o022 != 0 {
		return nil, fmt.Errorf("%s can be changed by somebody other than the owner of %s", name, program)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	c := &config{IdleSeconds: 900, LeaveSeconds: 10}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if !filepath.IsAbs(c.Execute) {
		return nil, fmt.Errorf("%s: execute must be an absolute path", name)
	}
	return c, nil
}
