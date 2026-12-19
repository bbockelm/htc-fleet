// Command htc-mac lets an HTCondor execution point run jobs on a Mac that
// other people use.
//
//	htc-mac guard     watch the owner and the job; a LaunchDaemon
//	htc-mac owner     tell HTCondor about the owner; a startd cron job
//	htc-mac gpus      describe the GPU to HTCondor
//	htc-mac settings  print HTCondor's share of the settings as its configuration
//	htc-mac profile   print the sandbox that jobs run in
//	htc-mac convert   convert the settings of an earlier release; for the installer
//
// Under the name job-wrapper it is HTCondor's USER_JOB_WRAPPER, and under the
// name prepare-job its hook, because HTCondor gives neither any arguments.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/macmini/sandbox"
)

func main() {
	command := filepath.Base(os.Args[0])
	args := os.Args[1:]
	if len(args) == 1 && args[0] == dyldCheck {
		reportDyld()
	}
	switch command {
	case "job-wrapper":
	case "prepare-job":
		command = "prepare"
	default:
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: htc-mac guard|owner|gpus|settings|profile|convert")
			os.Exit(2)
		}
		command = args[0]
	}
	if command == "convert" {
		var did string
		program, etc, err := programAndEtc()
		if err == nil {
			did, err = convert(program, etc)
		}
		if err != nil {
			did = "error: the settings were not converted, and no job runs: " + err.Error()
		}
		if did != "" {
			fmt.Fprintln(os.Stderr, "htc-mac:", did)
		}
		if err != nil {
			os.Exit(1)
		}
		return
	}
	c, err := loadConfig()
	if err == nil {
		switch command {
		case "job-wrapper":
			err = startJob(c, args)
			// The starter puts this file's text in the job's log.
			if name := os.Getenv("_CONDOR_WRAPPER_ERROR_FILE"); name != "" {
				_ = os.WriteFile(name, []byte("htc-mac: "+err.Error()+"\n"), 0o600)
			}
		case "guard":
			err = runGuard(c)
		case "owner":
			err = tellOwner(c)
		case "prepare":
			prepare(c)
		case "gpus":
			describeGPU(c)
		case "settings":
			err = tellSettings(c)
		case "profile":
			text, _, perr := sandbox.Options{Dir: c.Execute + "/dir_0", Software: c.Software, GPU: c.GPU, Port: c.Port, Proxy: c.Proxy}.Profile()
			fmt.Print(text)
			err = perr
		default:
			err = fmt.Errorf("unknown command %q", command)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "htc-mac:", err)
		os.Exit(1)
	}
}

// prepare has the machine cleaned before a job starts. If that fails the job
// goes back to the queue.
func prepare(c *config) {
	if err := ask(c.GuardSocket, "clean "+os.Getenv("_CONDOR_SCRATCH_DIR")); err != nil {
		fmt.Printf("HookStatusCode = 300\nHookStatusMessage = \"this Mac is not ready: %s\"\n", strings.Map(func(r rune) rune {
			if r < ' ' || r == '"' || r == '\\' {
				return ' '
			}
			return r
		}, err.Error()))
	}
}

// tellOwner prints the guard's report whenever something in it matters, and
// every ten seconds. A report that is missing or old says that the owner is back.
func tellOwner(c *config) error {
	const unknown = "OwnerBack = true\nMacReady = false\n"
	said, when := "", time.Time{}
	for {
		text := unknown
		if info, err := os.Stat(c.OwnerFile); err == nil && time.Since(info.ModTime()) < 10*time.Second {
			if data, err := os.ReadFile(c.OwnerFile); err == nil {
				text = string(data)
			}
		}
		var key string
		for line := range strings.Lines(text) {
			if strings.HasPrefix(line, "OwnerBack") || strings.HasPrefix(line, "MacReady") {
				key += line
			}
		}
		if key != said || time.Since(when) > 10*time.Second {
			if _, err := fmt.Print(text, "- update\n"); err != nil {
				return err
			}
			said, when = key, time.Now()
		}
		time.Sleep(250 * time.Millisecond)
	}
}
