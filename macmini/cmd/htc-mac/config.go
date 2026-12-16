//go:build darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// config is etc/htc-mac.json beside the directory that holds this program. The
// place is fixed so that a job cannot choose another through its environment.
type config struct {
	// What a lab decides
	AllowedUsers  []string `json:"allowed_users"`   // whose jobs may run, as "name@domain"; "*" for everybody's
	WhileLoggedIn bool     `json:"while_logged_in"` // jobs may run while somebody is logged in but idle
	Proxy         int      `json:"proxy"`           // the local port of the proxy that leads to the network; 0 for no network

	Execute string `json:"execute"`            // HTCondor's EXECUTE
	JobUser string `json:"job_user,omitempty"` // the account jobs run under; empty in a pool without root

	Software     string `json:"software,omitempty"` // programs that every job may read
	GPU          bool   `json:"gpu"`
	MemoryMB     int    `json:"memory_mb"` // for the job, GPU included
	MaxProcesses int    `json:"max_processes,omitempty"`
	Port         int    `json:"port,omitempty"` // a local port for the job's own server

	GuardSocket  string `json:"guard_socket"`
	OwnerFile    string `json:"owner_file"`              // the guard's report, for HTCondor
	IdleSeconds  int    `json:"idle_seconds"`            // how long the machine must be unused before a job starts
	LeaveSeconds int    `json:"leave_seconds"`           // how long a job has to leave before it is killed
	FreeDiskMB   int64  `json:"free_disk_mb,omitempty"`  // no job runs with less free disk than this
	SimulateIdle string `json:"simulate_idle,omitempty"` // for tests: a file that owner.Simulate reads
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
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &config{IdleSeconds: 900, LeaveSeconds: 10}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields() // a misspelled setting must not pass for its default
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if !filepath.IsAbs(c.Execute) {
		return nil, fmt.Errorf("%s: execute must be an absolute path", name)
	}
	if _, err := c.userListed(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return c, nil
}

var userRE = regexp.MustCompile(`^[A-Za-z0-9._+-]+@[A-Za-z0-9.-]+$`)

// userListed is the ClassAd expression for allowed_users. With nobody on the
// list it is false for every job.
func (c *config) userListed() (string, error) {
	if len(c.AllowedUsers) == 1 && c.AllowedUsers[0] == "*" {
		return "True", nil
	}
	for _, u := range c.AllowedUsers {
		if !userRE.MatchString(u) {
			return "", fmt.Errorf("allowed_users has %q, which is not name@domain", u)
		}
	}
	if len(c.AllowedUsers) == 0 {
		return "False", nil
	}
	return fmt.Sprintf(`stringListIMember(TARGET.User, "%s")`, strings.Join(c.AllowedUsers, ", ")), nil
}

// tellSettings prints the part of the settings that HTCondor has to know, as
// its configuration.
func tellSettings(c *config) error {
	listed, err := c.userListed()
	if err != nil {
		return err
	}
	fmt.Printf("UserListed = %s\nMEMORY = %d\n", listed, c.MemoryMB)
	return nil
}
