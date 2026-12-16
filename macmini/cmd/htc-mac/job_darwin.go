package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/bbockelm/htc-zygote/macmini/sandbox"
)

// startJob is HTCondor's USER_JOB_WRAPPER. The starter runs it as the slot's
// account with the job's command as its arguments. It confines itself and then
// becomes the job, or exits without having run it.
func startJob(c *config, command []string) error {
	if len(command) == 0 {
		return errors.New("no command")
	}
	if os.Geteuid() == 0 || os.Getuid() == 0 {
		return errors.New("a job must not run as root")
	}
	if c.JobUser != "" {
		u, err := user.Lookup(c.JobUser)
		if err != nil {
			return err
		}
		if u.Uid != strconv.Itoa(os.Getuid()) {
			return fmt.Errorf("running as uid %d, not as %s", os.Getuid(), c.JobUser)
		}
	}
	dir, err := jobDir(c.Execute, os.Getenv("_CONDOR_SCRATCH_DIR"), os.Getuid())
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	env := jobEnv(os.Environ(), dir, tmp, c)

	if c.GuardSocket != "" {
		if err := ask(c.GuardSocket, "start"); err != nil {
			return fmt.Errorf("the guard did not let the job start: %w", err)
		}
	}
	// Nothing that the starter has open may reach the job, except its input and output.
	for fd := 3; fd < 4096; fd++ {
		syscall.CloseOnExec(fd)
	}
	// A limit that the job cannot raise on how many processes it has. It counts
	// all processes of the account, so it makes sense only for an account of its own.
	if c.JobUser != "" && c.MaxProcesses > 0 {
		n := uint64(c.MaxProcesses)
		if err := syscall.Setrlimit(7, &syscall.Rlimit{Cur: n, Max: n}); err != nil { // RLIMIT_NPROC
			return err
		}
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	box := sandbox.Options{Dir: dir, Software: c.Software, GPU: c.GPU, Port: c.Port, Proxy: c.Proxy}
	if err := box.Enter(); err != nil {
		return err
	}
	// The kernel holds the job's first process to its memory. The guard looks
	// after the children, which do not inherit this.
	if c.MemoryMB > 0 {
		command = append([]string{"/usr/sbin/taskpolicy", "-m", strconv.Itoa(c.MemoryMB)}, command...)
	}
	return fmt.Errorf("%s: %w", command[0], syscall.Exec(command[0], command, env))
}

// jobDir returns the job's directory, if it is one that HTCondor made for this
// account: execute/dir_N, or scratch below that.
func jobDir(execute, name string, uid int) (string, error) {
	execute, err := filepath.EvalSymlinks(execute)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	top := dir
	if filepath.Base(dir) == "scratch" {
		top = filepath.Dir(dir)
	}
	if filepath.Dir(top) != execute || !strings.HasPrefix(filepath.Base(top), "dir_") {
		return "", fmt.Errorf("%s is not a job's directory", name)
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(dir, &st); err != nil {
		return "", err
	}
	if int(st.Uid) != uid || st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return "", fmt.Errorf("%s does not belong to uid %d", name, uid)
	}
	return dir, nil
}

// jobEnv keeps what the job asked for and points the rest at its directory.
func jobEnv(env []string, dir, tmp string, c *config) []string {
	set := map[string]string{"HOME": dir, "TMPDIR": tmp, "TMP": tmp, "TEMP": tmp, "USER": "job", "LOGNAME": "job", "CFFIXED_USER_HOME": dir}
	if c.Port != 0 {
		set["HTC_PORT"] = strconv.Itoa(c.Port)
	}
	if c.Proxy != 0 {
		proxy := "http://localhost:" + strconv.Itoa(c.Proxy)
		for _, name := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			set[name] = proxy
		}
	}
	var out []string
	path := false
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if _, ours := set[name]; ours {
			continue
		}
		path = path || name == "PATH" && value != ""
		out = append(out, kv)
	}
	if !path {
		out = append(out, "PATH=/usr/bin:/bin:/usr/sbin:/sbin")
	}
	for name, value := range set {
		out = append(out, name+"="+value)
	}
	return out
}
