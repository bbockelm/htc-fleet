// Package macpackage tests the scripts of the htc-mac package, which the
// chtc-mac release runs as its processes.
package macpackage

import (
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The package's own directories, which a test puts below a directory of its own.
var packageDirs = []string{"/opt/htc-mac", "/private/var/htc-mac"}

// mac is a pretend Mac with the package installed below root, and HTCondor
// laid out as its release has it.
type mac struct {
	t     *testing.T
	root  string
	stubs string // programs that stand in for the system's and record their arguments
}

func newMac(t *testing.T) *mac {
	t.Helper()
	// Short, for the guard's socket.
	root, err := os.MkdirTemp("", "mac")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	m := &mac{t: t, root: root, stubs: filepath.Join(root, "stubs")}
	opt, v := root+"/opt/htc-mac", root+"/private/var/htc-mac"
	for _, d := range []string{m.stubs, opt + "/etc", opt + "/bin", opt + "/libexec", opt + "/condor/bin", opt + "/condor/sbin", v + "/pool.d", v + "/tokens.d", v + "/execute", v + "/run", v + "/lock"} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	m.write(opt+"/etc/volume", oldVolume+"\n", 0o644)
	m.write(opt+"/etc/condor_config", "", 0o644)
	m.write(opt+"/etc/installed.conf", "CONDOR_IDS = 401.402\n", 0o644)
	for _, name := range []string{"start-condor", "make-jobs-dir", "jobs-volume", "reload-condor", "restart-condor", "check-pool", "ccb-token", "collector-relay"} {
		m.write(opt+"/libexec/"+name, m.script(name), 0o755)
	}
	// As in HTCondor's release: the daemons in sbin, the tools in bin.
	// condor_master waits for the htc-mac helpers that start-condor starts
	// beside it to have started, for the order of the lines: as many as
	// root/helpers says, or one, htc-mac follow-logs.
	m.write(opt+"/condor/sbin/condor_master", "#!/bin/sh\ni=0\nwant=$(cat "+root+"/helpers 2>/dev/null || echo 1)\n"+
		"while [ $i -lt 100 ] && [ \"$(cat "+root+"/ran 2>/dev/null | grep -c '^htc-mac ')\" -lt \"$want\" ]; do\n"+
		"    /bin/sleep 0.05; i=$((i + 1))\ndone\n"+m.recorder("condor_master", `"CONDOR_CONFIG=$CONDOR_CONFIG" "pid=$$"`)[len("#!/bin/sh\n"):], 0o755)
	// htc-mac settings prints root/settings; the rest is recorded.
	m.write(opt+"/bin/htc-mac", "#!/bin/sh\nif [ \"$1\" = settings ]; then cat "+root+"/settings 2>/dev/null; exit 0; fi\n"+
		m.recorder("htc-mac", `"parent=$PPID"`)[len("#!/bin/sh\n"):], 0o755)
	m.write(opt+"/condor/bin/condor_who", "#!/bin/sh\nexit 0\n", 0o755)
	// HTCondor's configuration, as 85-outbound.conf has it. HTC_MAC_COLLECTOR_RELAY,
	// which htc-mac settings prints, is what root/relay says, or false.
	m.write(opt+"/condor/bin/condor_config_val", "#!/bin/sh\n[ \"$CONDOR_CONFIG\" = "+opt+"/etc/condor_config ] || exit 1\n"+
		"on=$(awk 'tolower($0) ~ /^[[:blank:]]*use_outbound_ccb[[:blank:]]*=/ { v = $0; sub(/^[^=]*=[[:blank:]]*/, \"\", v); on = tolower(v) } END { print on }' "+v+"/pool.d/pool.conf)\n"+
		"case $1 in\nHTC_MAC_READY_FILE) [ \"$on\" = true ] && echo "+v+"/run/ready.conf && exit 0 ;;\n"+
		"HTC_MAC_COLLECTOR_RELAY) cat "+root+"/relay 2>/dev/null || echo false; exit 0 ;;\n"+
		"COLLECTOR_HOST) sed -n 's/^COLLECTOR_HOST = //p' "+v+"/pool.d/pool.conf | tail -n 1; exit 0 ;;\n"+
		"SHARED_PORT_DAEMON_AD_FILE) echo "+v+"/lock/shared_port_ad; exit 0 ;;\nesac\necho \"Not defined: $1\" >&2\nexit 1\n", 0o755)
	// The jobs' volume is mounted as start-condor mounts it.
	m.write(m.stubs+"/mount", "#!/bin/sh\necho \"/dev/disk3s7 on "+v+"/execute (apfs, local, nodev, nosuid, journaled, nobrowse, protect)\"\n", 0o755)
	// The owner and mode of the jobs' directory, as stat -f '%u %Lp' prints them.
	m.write(m.stubs+"/stat", "#!/bin/sh\ncat "+root+"/execute-stat\n", 0o755)
	m.execute("401 755")
	for _, name := range []string{"chown", "sleep", "pkill", "tmutil"} {
		m.write(m.stubs+"/"+name, m.recorder(name), 0o755)
	}
	// diskutil answers from root/disks: info-NAME (slashes as _) and list-CONTAINER.
	// It makes disk3s9, and fails to unmount while root/busy is there.
	m.write(m.stubs+"/diskutil", m.recorder("diskutil")+"case \"$1 $2\" in\n"+
		"\"info -plist\") f="+root+"/disks/info-$(echo \"$3\" | tr / _); [ -e \"$f\" ] && exec cat \"$f\"; exit 1 ;;\n"+
		"\"apfs list\") exec cat "+root+"/disks/list-$4 ;;\n"+
		"\"apfs addVolume\") echo 'Created new APFS Volume disk3s9'; exit 0 ;;\n"+
		"\"unmount \"*) [ ! -e "+root+"/busy ] ;;\nesac\n", 0o755)
	m.write(m.stubs+"/df", "#!/bin/sh\necho 'Filesystem 1M-blocks Used Available Capacity iused ifree %iused Mounted on'\n"+
		"echo '/dev/disk3s5 900000 300000 30000 10% 1 2 0% /System/Volumes/Data'\n", 0o755)
	if err := os.Mkdir(root+"/disks", 0o750); err != nil {
		t.Fatal(err)
	}
	m.volume(oldVolume, "HTCJobs", "", 1000*mib)
	m.disk("_System_Volumes_Data", map[string]any{"APFSContainerReference": "disk3"})
	m.disk("disk3s9", map[string]any{"VolumeUUID": newVolume, "APFSContainerReference": "disk3"})
	m.pool("COLLECTOR_HOST = cm.example.org\nAllowedJobs = True\n")
	return m
}

// The jobs' volume that the package made, and the one that jobs-volume makes.
const (
	oldVolume = "5F0E2D1C-0000-4000-8000-000000000000"
	newVolume = "9A8B7C6D-0000-4000-8000-000000000000"
	mib       = 1 << 20
)

// plist is v as a property list, of strings, numbers, maps and slices.
func plist(v any) string {
	var b strings.Builder
	var put func(any)
	put = func(v any) {
		switch v := v.(type) {
		case string:
			b.WriteString("<string>" + v + "</string>")
		case int:
			b.WriteString("<integer>" + strconv.Itoa(v) + "</integer>")
		case []any:
			b.WriteString("<array>")
			for _, e := range v {
				put(e)
			}
			b.WriteString("</array>")
		case map[string]any:
			b.WriteString("<dict>")
			for _, k := range slices.Sorted(maps.Keys(v)) {
				b.WriteString("<key>" + k + "</key>")
				put(v[k])
			}
			b.WriteString("</dict>")
		}
	}
	put(v)
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<plist version="1.0">` + b.String() + "</plist>\n"
}

// disk is what diskutil info -plist says of name.
func (m *mac) disk(name string, info map[string]any) {
	m.write(m.root+"/disks/info-"+name, plist(info), 0o644)
}

// volume is a volume of container disk3, its only one, with the quota in bytes.
func (m *mac) volume(uuid, name, mountPoint string, quota int) {
	m.disk(uuid, map[string]any{"VolumeUUID": uuid, "VolumeName": name, "MountPoint": mountPoint, "APFSContainerReference": "disk3"})
	m.write(m.root+"/disks/list-disk3", plist(map[string]any{"Containers": []any{map[string]any{"Volumes": []any{
		map[string]any{"APFSVolumeUUID": "0D0D0D0D-0000-4000-8000-000000000000", "Name": "Data", "CapacityQuota": 0},
		map[string]any{"APFSVolumeUUID": uuid, "Name": name, "CapacityQuota": quota},
	}}}}), 0o644)
}

func (m *mac) write(path, text string, mode os.FileMode) {
	m.t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		m.t.Fatal(err)
	}
}

// script is a script of the package with its directories below root, and
// the stubs first on the PATH that it sets.
func (m *mac) script(name string) string {
	m.t.Helper()
	b, err := os.ReadFile(name) //nolint:gosec // the package's own file
	if err != nil {
		m.t.Fatal(err)
	}
	text, rest := string(b), string(b)
	for _, d := range packageDirs {
		text = strings.ReplaceAll(text, d, m.root+d)
		rest = strings.ReplaceAll(rest, d, "")
	}
	if strings.Contains(rest, "/opt/") || strings.Contains(rest, "/private/") {
		m.t.Fatalf("%s names a directory other than %s, which this test does not move", name, strings.Join(packageDirs, " and "))
	}
	switch n := strings.Count(text, " PATH="); n {
	case 0:
	case 1:
		text = strings.Replace(text, " PATH=", " PATH="+m.stubs+":", 1)
	default:
		m.t.Fatalf("%s sets PATH %d times", name, n)
	}
	return text
}

// recorder is a program that appends its name, its arguments and more to
// root/ran, one line each time it runs.
func (m *mac) recorder(name string, more ...string) string {
	return "#!/bin/sh\necho " + name + ` "$@" ` + strings.Join(more, " ") + " >> " + m.root + "/ran\n"
}

// execute is what stat says of the jobs' directory: its owner and mode.
func (m *mac) execute(text string) { m.write(m.root+"/execute-stat", text+"\n", 0o644) }

func (m *mac) pool(text string) { m.write(m.root+"/private/var/htc-mac/pool.d/pool.conf", text, 0o644) }

// guard listens where the guard does.
func (m *mac) guard() {
	m.t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(m.t.Context(), "unix", m.root+"/private/var/htc-mac/run/guard")
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = ln.Close() })
}

// run runs a script of the package with the PATH and the umask of
// htc-zygote's hooks, and returns its output, whether it succeeded, and what
// the stubs recorded.
func (m *mac) run(name string) (out string, ok bool, ran string) {
	m.t.Helper()
	cmd := exec.CommandContext(m.t.Context(), "bash", "-c", `umask 077 && exec bash "$0"`, m.root+"/opt/htc-mac/libexec/"+name) //nolint:gosec // the test's own copy
	cmd.Env = []string{"PATH=" + m.stubs + ":/usr/bin:/bin:/usr/sbin:/sbin"}
	b, err := cmd.CombinedOutput()
	r, _ := os.ReadFile(m.root + "/ran") //nolint:gosec // the test's own file
	_ = os.Remove(m.root + "/ran")
	return string(b), err == nil, string(r)
}

func TestStartCondor(t *testing.T) {
	m := newMac(t)
	m.guard()
	out, ok, ran := m.run("start-condor")
	lines := strings.Split(strings.TrimSuffix(ran, "\n"), "\n")
	last := lines[len(lines)-1]
	want := "condor_master -f CONDOR_CONFIG=" + m.root + "/opt/htc-mac/etc/condor_config pid="
	if !ok || !strings.HasPrefix(last, want) {
		t.Fatalf("start-condor did not run HTCondor's condor_master:\n%s\nthe stubs ran:\n%s", out, ran)
	}
	// htc-mac follow-logs runs beside it, as its child, so that it ends with it.
	if follow := "htc-mac follow-logs parent=" + strings.TrimPrefix(last, want); len(lines) < 2 || lines[len(lines)-2] != follow {
		t.Errorf("start-condor did not start %q before condor_master; the stubs ran:\n%s", follow, ran)
	}
	// HTCondor's account, by the numbers that HTCondor is given, owns the jobs' directory.
	// The top of the volume is root's, and the jobs' directory below it HTCondor's.
	if !strings.Contains(ran, "chown root:wheel "+m.root+"/private/var/htc-mac/execute\n") {
		t.Errorf("start-condor did not give the top of the jobs' volume to root; the stubs ran:\n%s", ran)
	}
	if !strings.Contains(ran, "chown 401:402 "+m.root+"/private/var/htc-mac/execute/execute\n") {
		t.Errorf("start-condor did not give the jobs' directory to HTCondor's account; the stubs ran:\n%s", ran)
	}
	if fi, err := os.Lstat(m.root + "/private/var/htc-mac/execute/execute"); err != nil || !fi.IsDir() {
		t.Errorf("start-condor did not make the jobs' directory: %v", err)
	}
}

// A link where the jobs' directory goes is replaced by a directory, and what it
// points at is left alone.
func TestStartCondorReplacesALink(t *testing.T) {
	m := newMac(t)
	m.guard()
	elsewhere := m.root + "/elsewhere"
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	jobs := m.root + "/private/var/htc-mac/execute/execute"
	if err := os.Symlink(elsewhere, jobs); err != nil {
		t.Fatal(err)
	}
	out, ok, ran := m.run("start-condor")
	fi, err := os.Lstat(jobs)
	if !ok || err != nil || !fi.IsDir() || strings.Contains(ran, elsewhere) {
		t.Fatalf("with a link for the jobs' directory: succeeded %t, %v\n%s\nthe stubs ran:\n%s", ok, err, out, ran)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Errorf("what the link pointed at is gone: %v", err)
	}
}

// When the jobs' directory is not HTCondor's after start-condor gave it to
// HTCondor, HTCondor would take no jobs, so it does not start, and says why.
func TestStartCondorChecksTheJobsDirectory(t *testing.T) {
	for _, seen := range []string{"0 755", "99 755", "401 777", "4010 755", "401 7550", ""} {
		m := newMac(t)
		m.guard()
		m.execute(seen)
		out, ok, ran := m.run("start-condor")
		if ok || strings.Contains(ran, "condor_master") || strings.Count(out, "\n") != 1 ||
			!strings.Contains(out, "the jobs' directory "+m.root+"/private/var/htc-mac/execute/execute belongs to user ") ||
			!strings.Contains(out, "HTCondor needs user 401 and mode 755") {
			t.Errorf("with the jobs' directory %q: succeeded %t\n%s\nthe stubs ran:\n%s", seen, ok, out, ran)
		}
	}
	m := newMac(t)
	m.guard()
	m.write(m.root+"/opt/htc-mac/etc/installed.conf", "CONDOR_IDS = \n", 0o644)
	if out, ok, ran := m.run("start-condor"); ok || strings.Contains(ran, "chown") || strings.Contains(ran, "condor_master") {
		t.Errorf("without HTCondor's account: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
}

// An upgrade keeps the top of the jobs' volume root's, and, where the volume is
// mounted, makes the jobs' directory as start-condor does, for the HTCondor
// that goes on running.
func TestPostinstallLeavesTheJobsDirectory(t *testing.T) {
	data, err := os.ReadFile("scripts/postinstall")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if strings.Contains(line, "$var/execute/") {
			t.Errorf("postinstall touches the jobs' directory itself, not by make-jobs-dir:\n%s", line)
		}
		if strings.Contains(line, `"$var/execute"`) && strings.Contains(line, "$uid") {
			t.Errorf("postinstall gives the top of the jobs' volume to HTCondor:\n%s", line)
		}
	}
	text := string(data)
	if !strings.Contains(text, "\n"+`install -d -o root -g wheel -m 755 "$var/execute"`+"\n") {
		t.Error("postinstall does not keep the top of the jobs' volume root's")
	}
	mounted := "if mount | grep -q \" on $var/execute (apfs, \"; then\n    /opt/htc-mac/libexec/make-jobs-dir\nfi\n"
	if !strings.Contains(text, mounted) {
		t.Error("postinstall does not make the jobs' directory on a mounted jobs' volume")
	}
	if strings.Index(text, mounted) < strings.Index(text, "installed.conf\n") {
		t.Error("postinstall makes the jobs' directory before it writes which account HTCondor runs as")
	}
}

func TestStartCondorWaitsForTheGuard(t *testing.T) {
	m := newMac(t)
	out, ok, ran := m.run("start-condor")
	if ok || !strings.Contains(out, "waiting for the guard") || strings.Contains(ran, "condor_master") || strings.Contains(ran, "follow-logs") {
		t.Fatalf("without the guard: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
}

func TestStartCondorRefusesMoreThanThePool(t *testing.T) {
	m := newMac(t)
	m.guard()
	m.pool("COLLECTOR_HOST = cm.example.org\nDAEMON_LIST = MASTER, STARTD, SCHEDD\n")
	out, ok, ran := m.run("start-condor")
	if ok || strings.Contains(ran, "condor_master") {
		t.Fatalf("with more than the pool's settings: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
}

func TestReloadCondor(t *testing.T) {
	m := newMac(t)
	out, ok, ran := m.run("reload-condor")
	if !ok || ran != "pkill -HUP -U root -x condor_master\n" {
		t.Fatalf("reload-condor: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
	m.pool("COLLECTOR_HOST = cm.example.org\ninclude : /etc/passwd\n")
	if out, ok, ran := m.run("reload-condor"); ok || ran != "" {
		t.Fatalf("with more than the pool's settings: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
}

// check-pool takes the pool's settings with the values that the release
// allows, and nothing else.
func TestCheckPool(t *testing.T) {
	for _, text := range []string{
		"COLLECTOR_HOST = cm.example.org\nAllowedJobs = True\n",
		"# the release's settings\n\nCOLLECTOR_HOST = cm.example.org\nAllowedJobs = True\nUSE_OUTBOUND_CCB = false\nCCB_OUTBOUND_NEXT_HOP = \n",
		"USE_OUTBOUND_CCB = true\nCCB_OUTBOUND_NEXT_HOP = wss://htc-fleet-ccb.example.org/ccb/tunnel\n",
		"use_outbound_ccb=TRUE\nccb_outbound_next_hop=wss://ccb.example.org:8443/ccb_tunnel-1\n",
		"USE_OUTBOUND_CCB = False\t\nCCB_OUTBOUND_NEXT_HOP =\n",
	} {
		if out, ok := checkPool(t, text); !ok {
			t.Errorf("check-pool refuses %q:\n%s", text, out)
		}
	}
	for _, text := range []string{
		"USE_OUTBOUND_CCB = yes\n",
		"USE_OUTBOUND_CCB = 1\n",
		"USE_OUTBOUND_CCB =\n",
		"USE_OUTBOUND_CCB = true false\n",
		"USE_OUTBOUND_CCB = $(ENABLE)\n",
		"USE_OUTBOUND_CCB = \"true\"\n",
		"CCB_OUTBOUND_NEXT_HOP = ws://ccb.example.org/ccb/tunnel\n",
		"CCB_OUTBOUND_NEXT_HOP = https://ccb.example.org/ccb/tunnel\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/a b\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/a\tb\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/\"x\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/$(X)\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/a\\\n",
		"CCB_OUTBOUND_NEXT_HOP = wss://a.example.org, wss://b.example.org\n",
		"CCB.CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org\n",
		"CCB_OUTBOUND_PROXY = True\n",
	} {
		if out, ok := checkPool(t, text); ok {
			t.Errorf("check-pool takes %q:\n%s", text, out)
		}
	}
}

func checkPool(t *testing.T, text string) (string, bool) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pool.conf"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), "bash", "check-pool", dir).CombinedOutput() //nolint:gosec // the test's own directory
	return string(out), err == nil
}

// With USE_OUTBOUND_CCB, start-condor and reload-condor give htc-ccb, which
// runs as HTCondor's account, a copy of the pool's token; without it, there
// is none.
func TestCCBToken(t *testing.T) {
	m := newMac(t)
	m.guard()
	v := m.root + "/private/var/htc-mac"
	m.write(v+"/tokens.d/pool", "the token\n", 0o600)
	m.pool("COLLECTOR_HOST = cm.example.org\nAllowedJobs = True\nUSE_OUTBOUND_CCB = true\nCCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/ccb/tunnel\n")
	for _, script := range []string{"start-condor", "reload-condor"} {
		_ = os.RemoveAll(v + "/ccb-tokens.d")
		out, ok, ran := m.run(script)
		if !ok {
			t.Fatalf("%s with the tunnel: failed\n%s\nthe stubs ran:\n%s", script, out, ran)
		}
		if want := "chown root:402 " + v + "/ccb-tokens.d\nchown 401:402 " + v + "/ccb-tokens.d/pool.new\n"; !strings.Contains(ran, want) {
			t.Errorf("%s did not give the copy to HTCondor's account; the stubs ran:\n%s", script, ran)
		}
		if b, err := os.ReadFile(v + "/ccb-tokens.d/pool"); err != nil || string(b) != "the token\n" { //nolint:gosec // the test's own file
			t.Errorf("%s: the copy holds %q: %v", script, b, err)
		}
		if fi, err := os.Stat(v + "/ccb-tokens.d/pool"); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: the copy is %v: %v", script, fi.Mode(), err)
		}
		if fi, err := os.Stat(v + "/ccb-tokens.d"); err != nil || fi.Mode().Perm() != 0o750 {
			t.Errorf("%s: the copy's directory is %v: %v", script, fi.Mode(), err)
		}
	}
	// A link in its place is replaced, and what it points at is left alone.
	_ = os.RemoveAll(v + "/ccb-tokens.d")
	elsewhere := m.root + "/elsewhere"
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, v+"/ccb-tokens.d"); err != nil {
		t.Fatal(err)
	}
	if out, ok, ran := m.run("reload-condor"); !ok || strings.Contains(ran, elsewhere) {
		t.Fatalf("with a link for the copy's directory: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
	if fi, err := os.Lstat(v + "/ccb-tokens.d"); err != nil || !fi.IsDir() {
		t.Errorf("the link is still there: %v", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("the copy went where the link pointed: %v", entries)
	}
	// Turned off, the copy goes, and the scripts run what they ran before.
	for _, text := range []string{
		"COLLECTOR_HOST = cm.example.org\nAllowedJobs = True\nUSE_OUTBOUND_CCB = false\nCCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/ccb/tunnel\n",
		"COLLECTOR_HOST = cm.example.org\nAllowedJobs = True\n",
		"USE_OUTBOUND_CCB = true\nUSE_OUTBOUND_CCB = FALSE\n",
	} {
		m.pool(text)
		if _, _, ran := m.run("reload-condor"); ran != "pkill -HUP -U root -x condor_master\n" {
			t.Errorf("with %q, reload-condor ran:\n%s", text, ran)
		}
		if _, err := os.Lstat(v + "/ccb-tokens.d"); !os.IsNotExist(err) {
			t.Errorf("with %q the copy is still there: %v", text, err)
		}
		if err := os.Mkdir(v+"/ccb-tokens.d", 0o750); err != nil {
			t.Fatal(err)
		}
	}
	// Without the pool's token so far, there is no copy, and HTCondor starts.
	_ = os.Remove(v + "/tokens.d/pool")
	m.pool("USE_OUTBOUND_CCB = true\n")
	if out, ok, ran := m.run("start-condor"); !ok || strings.Contains(ran, "ccb-tokens.d") {
		t.Errorf("without the pool's token: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
	if _, err := os.Lstat(v + "/ccb-tokens.d"); !os.IsNotExist(err) {
		t.Errorf("without the pool's token, the copy's directory is there: %v", err)
	}
}

// With HTC_MAC_COLLECTOR_RELAY and the pool's token, start-condor and
// reload-condor name the pool's collector in collector.conf and give htc-mac
// collector-relay, which runs as HTCondor's account, a copy of the token;
// otherwise there is neither.
func TestCollectorRelay(t *testing.T) {
	m := newMac(t)
	m.guard()
	v := m.root + "/private/var/htc-mac"
	conf, dir := v+"/run/collector.conf", v+"/relay-tokens.d"
	m.write(v+"/tokens.d/pool", "the token\n", 0o600)
	m.write(m.root+"/relay", "True\n", 0o644)
	m.pool("COLLECTOR_HOST = <192.0.2.1:9618?sock=collector>, cm.example.org:9619\nAllowedJobs = True\n")
	for _, script := range []string{"start-condor", "reload-condor"} {
		_ = os.RemoveAll(dir)
		_ = os.Remove(conf)
		out, ok, ran := m.run(script)
		if !ok {
			t.Fatalf("%s: failed\n%s\nthe stubs ran:\n%s", script, out, ran)
		}
		if b, err := os.ReadFile(conf); err != nil || string(b) != "HTC_MAC_POOL_COLLECTOR = <192.0.2.1:9618?sock=collector>, cm.example.org:9619\n" { //nolint:gosec // the test's own file
			t.Errorf("%s: collector.conf holds %q: %v", script, b, err)
		}
		// HTCondor's account reads it, whatever the umask of htc-zygote's hooks.
		if fi, err := os.Stat(conf); err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: collector.conf is %v: %v", script, fi.Mode(), err)
		}
		if want := "chown root:402 " + dir + "\nchown 401:402 " + dir + "/pool.new\n"; !strings.Contains(ran, want) {
			t.Errorf("%s did not give the copy to HTCondor's account; the stubs ran:\n%s", script, ran)
		}
		if b, err := os.ReadFile(dir + "/pool"); err != nil || string(b) != "the token\n" { //nolint:gosec // the test's own file
			t.Errorf("%s: the copy holds %q: %v", script, b, err)
		}
		if fi, err := os.Stat(dir + "/pool"); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: the copy is %v: %v", script, fi.Mode(), err)
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o750 {
			t.Errorf("%s: the copy's directory is %v: %v", script, fi.Mode(), err)
		}
	}
	// A link in its place is replaced, and what it points at is left alone.
	_ = os.RemoveAll(dir)
	elsewhere := m.root + "/elsewhere"
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	if out, ok, ran := m.run("reload-condor"); !ok || strings.Contains(ran, elsewhere) {
		t.Fatalf("with a link for the copy's directory: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		t.Errorf("the link is still there: %v", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("the copy went where the link pointed: %v", entries)
	}
	// Turned off, without the token, or with more than an address in
	// COLLECTOR_HOST, both go, and the scripts run what they ran before.
	for _, tc := range []struct{ relay, pool, token, out string }{
		{relay: "False\n", pool: "COLLECTOR_HOST = cm.example.org\n", token: "the token\n"},
		{relay: "", pool: "COLLECTOR_HOST = cm.example.org\n", token: "the token\n"},
		{relay: "true\n", pool: "COLLECTOR_HOST = cm.example.org\n"},
		{relay: "true\n", pool: "COLLECTOR_HOST = $(OTHER)\n", token: "the token\n",
			out: "the collector relay is off: COLLECTOR_HOST is not an address: $(OTHER)\n"},
	} {
		_ = os.Remove(m.root + "/relay")
		if tc.relay != "" {
			m.write(m.root+"/relay", tc.relay, 0o644)
		}
		_ = os.Remove(v + "/tokens.d/pool")
		if tc.token != "" {
			m.write(v+"/tokens.d/pool", tc.token, 0o600)
		}
		m.pool(tc.pool)
		m.write(conf, "HTC_MAC_POOL_COLLECTOR = old.example.org\n", 0o644)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if out, _, ran := m.run("reload-condor"); ran != "pkill -HUP -U root -x condor_master\n" || out != tc.out {
			t.Errorf("with %+v, reload-condor said %q and ran:\n%s", tc, out, ran)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("with %+v the copy is still there: %v", tc, err)
		}
		if _, err := os.Lstat(conf); !os.IsNotExist(err) {
			t.Errorf("with %+v collector.conf is still there: %v", tc, err)
		}
	}
}

// With USE_OUTBOUND_CCB, each start of HTCondor begins without the startd and
// with no address of the shared port's, and htc-mac await-ccb starts beside
// condor_master. Without it, HTCondor starts as before.
func TestStartCondorHoldsTheStartd(t *testing.T) {
	m := newMac(t)
	m.guard()
	v := m.root + "/private/var/htc-mac"
	m.pool("COLLECTOR_HOST = cm.example.org\nUSE_OUTBOUND_CCB = true\nCCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/ccb/tunnel\n")
	m.write(v+"/run/ready.conf", "HTC_MAC_READY_DAEMONS = , STARTD\n", 0o644)
	m.write(v+"/lock/shared_port_ad", "MyAddress = \"<192.168.0.22:9618?CCBID=172.27.0.2:9618#2>\"\n", 0o644)
	m.write(m.root+"/helpers", "2\n", 0o644)
	out, ok, ran := m.run("start-condor")
	lines := strings.Split(strings.TrimSuffix(ran, "\n"), "\n")
	_, pid, found := strings.Cut(lines[len(lines)-1], "condor_master -f CONDOR_CONFIG="+m.root+"/opt/htc-mac/etc/condor_config pid=")
	if !ok || !found {
		t.Fatalf("start-condor did not run condor_master:\n%s\nthe stubs ran:\n%s", out, ran)
	}
	for _, want := range []string{"htc-mac follow-logs parent=" + pid + "\n", "htc-mac await-ccb parent=" + pid + "\n"} {
		if !strings.Contains(ran, want) {
			t.Errorf("start-condor did not start %q beside condor_master; the stubs ran:\n%s", want, ran)
		}
	}
	if b, err := os.ReadFile(v + "/run/ready.conf"); err != nil || string(b) != "HTC_MAC_READY_DAEMONS =\n" { //nolint:gosec // the test's own file
		t.Errorf("ready.conf holds %q: %v", b, err)
	}
	if _, err := os.Lstat(v + "/lock/shared_port_ad"); !os.IsNotExist(err) {
		t.Errorf("the earlier run's address is still there: %v", err)
	}
	// Without the setting: no await-ccb, no ready.conf, and the address is the master's to remove.
	_ = os.Remove(m.root + "/helpers")
	m.pool("COLLECTOR_HOST = cm.example.org\nUSE_OUTBOUND_CCB = false\n")
	m.write(v+"/run/ready.conf", "HTC_MAC_READY_DAEMONS = , STARTD\n", 0o644)
	m.write(v+"/lock/shared_port_ad", "MyAddress = \"<192.168.0.22:9618>\"\n", 0o644)
	out, ok, ran = m.run("start-condor")
	if !ok || strings.Contains(ran, "await-ccb") || !strings.Contains(ran, "htc-mac follow-logs") {
		t.Errorf("without the tunnel: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
	if _, err := os.Lstat(v + "/run/ready.conf"); !os.IsNotExist(err) {
		t.Errorf("without the tunnel, ready.conf is still there: %v", err)
	}
	if _, err := os.Lstat(v + "/lock/shared_port_ad"); err != nil {
		t.Errorf("without the tunnel, start-condor removed the address: %v", err)
	}
}

// When a reload turns USE_OUTBOUND_CCB on, the startd keeps running: with
// no ready.conf, reload-condor writes one with the startd. One that
// start-condor wrote stays.
func TestReloadCondorKeepsTheStartd(t *testing.T) {
	m := newMac(t)
	ready := m.root + "/private/var/htc-mac/run/ready.conf"
	m.pool("COLLECTOR_HOST = cm.example.org\nUSE_OUTBOUND_CCB = true\n")
	if out, ok, ran := m.run("reload-condor"); !ok || ran != "pkill -HUP -U root -x condor_master\n" {
		t.Fatalf("reload-condor: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
	if b, err := os.ReadFile(ready); err != nil || string(b) != "HTC_MAC_READY_DAEMONS = , STARTD\n" { //nolint:gosec // the test's own file
		t.Errorf("ready.conf holds %q: %v", b, err)
	}
	m.write(ready, "HTC_MAC_READY_DAEMONS =\n", 0o644)
	if _, ok, _ := m.run("reload-condor"); !ok {
		t.Fatal("reload-condor failed")
	}
	if b, err := os.ReadFile(ready); err != nil || string(b) != "HTC_MAC_READY_DAEMONS =\n" { //nolint:gosec // the test's own file
		t.Errorf("while the startd waits, ready.conf holds %q: %v", b, err)
	}
	_ = os.Remove(ready)
	m.pool("COLLECTOR_HOST = cm.example.org\n")
	if _, ok, _ := m.run("reload-condor"); !ok {
		t.Fatal("reload-condor failed")
	}
	if _, err := os.Lstat(ready); !os.IsNotExist(err) {
		t.Errorf("without the tunnel, reload-condor wrote ready.conf: %v", err)
	}
}

// opening is the Mac that open-app finds.
type opening struct {
	user     string // at the screen, as stat says
	ran      bool   // pkill found the app running
	lingers  bool   // and it did not quit
	enrolled bool   // the state has a host ID
	settings string // a file in htc-zygote's config.d, by name, with its text
	env      []string
}

// openApp runs scripts/open-app with the app and htc-zygote's files below
// root and the stubs first on its PATH. It returns whether it succeeded and
// what the stubs recorded.
func (m *mac) openApp(o opening) (bool, string) {
	m.t.Helper()
	app := m.root + "/Applications/HTC Fleet.app"
	etc, db := m.root+"/etc/htc-zygote", m.root+"/var/db/htc-zygote"
	_ = os.RemoveAll(etc)
	_ = os.RemoveAll(db)
	for _, d := range []string{app + "/Contents/MacOS", etc + "/config.d", db} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			m.t.Fatal(err)
		}
	}
	m.write(etc+"/htc-zygote.conf", "LOCAL_CONFIG_DIR = /etc/htc-zygote/config.d\n", 0o644)
	m.write(etc+"/config.d/00-install.conf", "FLEETD_URL = https://fleet.example.org\n", 0o644)
	m.write(etc+"/config.d/10-mac.conf", "ZYGOTE_ALLOWED_ENVIRONMENT =\n", 0o644)
	if name, text, ok := strings.Cut(o.settings, "\n"); ok {
		m.write(etc+"/config.d/"+name, text, 0o644)
	}
	state := `{"service":"https://fleet.example.org","max_epoch":0}`
	if o.enrolled {
		state = `{"service":"https://fleet.example.org","host_id":"h-1","max_epoch":0}`
	}
	m.write(db+"/state.json", state, 0o600)
	text := m.script("scripts/open-app")
	text = strings.ReplaceAll(text, "/Applications/HTC Fleet.app", app)
	text = strings.ReplaceAll(text, "/etc/htc-zygote", etc)
	text = strings.ReplaceAll(text, "/var/db/htc-zygote", db)
	m.write(m.root+"/open-app", text, 0o755)
	m.write(m.stubs+"/stat", "#!/bin/sh\necho "+o.user+"\n", 0o755)
	m.write(m.stubs+"/id", "#!/bin/sh\necho 501\n", 0o755)
	m.write(m.stubs+"/pgrep", "#!/bin/sh\nexit "+map[bool]string{true: "0", false: "1"}[o.lingers]+"\n", 0o755)
	// As plutil -extract host_id raw does with JSON.
	m.write(m.stubs+"/plutil", "#!/bin/sh\nfor f; do :; done\ngrep -q '\"host_id\"' \"$f\"\n", 0o755)
	status := map[bool]string{true: "0", false: "1"}[o.ran]
	m.write(m.stubs+"/pkill", m.recorder("pkill")+"exit "+status+"\n", 0o755)
	for _, name := range []string{"launchctl", "sudo", "open"} {
		m.write(m.stubs+"/"+name, m.recorder(name), 0o755)
	}
	cmd := exec.CommandContext(m.t.Context(), "bash", m.root+"/open-app") //nolint:gosec // the test's own copy
	cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, o.env...)
	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		m.t.Logf("open-app: %s", out)
	}
	r, _ := os.ReadFile(m.root + "/ran") //nolint:gosec // the test's own file
	_ = os.Remove(m.root + "/ran")
	return err == nil, string(r)
}

func TestOpenApp(t *testing.T) {
	m := newMac(t)
	app := m.root + "/Applications/HTC Fleet.app"
	open := "launchctl asuser 501 sudo -u alice open -a " + app + " --args --installed\n"
	quiet := "launchctl asuser 501 sudo -u alice open -a " + app + "\n"
	site := "50-site.conf\n# the lab's\nFLEETD_URL = https://lab.example.org\n"
	for _, c := range []struct {
		name string
		o    opening
		want string // what ran after pkill
	}{
		{"after Installer", opening{user: "alice"}, open},
		{"after an upgrade in Installer", opening{user: "alice", ran: true}, open},
		{"after the installer command", opening{user: "alice", env: []string{"COMMAND_LINE_INSTALL=1"}}, ""},
		{"after an upgrade with the installer command", opening{user: "alice", ran: true, env: []string{"COMMAND_LINE_INSTALL=1"}}, open},
		{"after an app that would not quit", opening{user: "alice", ran: true, lingers: true}, strings.Repeat("sleep 0.5\n", 10) + "pkill -9 -U 501 -x htc-fleet-app\nsleep 0.5\n" + open},
		{"on a connected Mac", opening{user: "alice", enrolled: true}, quiet},
		{"on a connected Mac, after an upgrade", opening{user: "alice", ran: true, enrolled: true}, quiet},
		{"with the administrator's fleet", opening{user: "alice", settings: site}, quiet},
		{"with the administrator's other settings", opening{user: "alice", settings: "50-site.conf\nZYGOTE_ALLOWED_USERS = alice\n# FLEETD_URL = x\n"}, open},
		{"at the login window", opening{user: "loginwindow"}, ""},
		{"with nobody there", opening{user: "root"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ok, ran := m.openApp(c.o)
			first, rest, _ := strings.Cut(ran, "\n")
			if !ok {
				t.Errorf("failed")
			}
			if c.o.user == "alice" && first != "pkill -U 501 -x htc-fleet-app" || c.o.user != "alice" && ran != "" {
				t.Errorf("first ran %q", ran)
			}
			if c.o.user == "alice" && rest != c.want {
				t.Errorf("then ran %q, want %q", rest, c.want)
			}
		})
	}
}

// The postinstall opens the app last, and remove takes it away.
func TestPackageHasTheApp(t *testing.T) {
	post, err := os.ReadFile("scripts/postinstall")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(post)), "\n")
	if lines[len(lines)-1] != `"$(dirname "$0")/open-app"` {
		t.Errorf("postinstall ends with %q", lines[len(lines)-1])
	}
	remove, err := os.ReadFile("remove")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pkill -x htc-fleet-app\n", ` "/Applications/HTC Fleet.app"` + "\n"} {
		if !strings.Contains(string(remove), want) {
			t.Errorf("remove lacks %q", want)
		}
	}
}

// An upgrade has restart-condor end HTCondor, for launchd to start this
// version's start-condor.
func TestPostinstallRestartsHTCondor(t *testing.T) {
	data, err := os.ReadFile("scripts/postinstall")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	i := strings.Index(text, "\n/opt/htc-mac/libexec/restart-condor\n")
	if i < 0 {
		t.Fatal("postinstall does not restart HTCondor")
	}
	if j := strings.Index(text, "make-jobs-dir"); j < 0 || j > i {
		t.Error("postinstall ends HTCondor before it makes the jobs' directory")
	}
	if strings.Contains(text, "pkill") {
		t.Error("postinstall ends HTCondor itself, not by restart-condor")
	}
}

// restarting is what restart-condor finds: condor_master is seen by the first
// seen calls of pgrep, and condor_off says answer.
type restarting struct {
	seen   int
	answer string
}

// restart runs restart-condor. It returns its output, whether it succeeded,
// and what the stubs recorded.
func (m *mac) restart(r restarting) (out string, ok bool, ran string) {
	m.t.Helper()
	m.write(m.root+"/seen", strconv.Itoa(r.seen)+"\n", 0o644)
	m.write(m.stubs+"/pgrep", "#!/bin/sh\n[ \"$*\" = \"-U root -x condor_master\" ] || exit 2\n"+
		"n=$(cat "+m.root+"/seen)\n[ \"$n\" -gt 0 ] || exit 1\necho $((n - 1)) > "+m.root+"/seen\necho 4242\n", 0o755)
	m.write(m.root+"/opt/htc-mac/condor/sbin/condor_off", m.recorder("condor_off", `"CONDOR_CONFIG=$CONDOR_CONFIG"`)+
		"cat <<'EOF'\n"+r.answer+"EOF\n", 0o755)
	return m.run("restart-condor")
}

// condor_master drains the startd and exits, and launchd starts this
// version's start-condor. Without the drain, condor_master is ended; and
// after two minutes, ended at once.
func TestRestartCondor(t *testing.T) {
	off := "condor_off -master -drain -reason htc-mac is being upgraded CONDOR_CONFIG="
	drained := "Response to MASTER_OFF command from master <127.0.0.1:9618>\n\tDraining = [ STARTD = \"1\" ]\n\tSuccess = true\n"
	denied := "ERROR\nSECMAN:2010:Received \"DENIED\" from server for user root@mac-scavenge using method FS.\n" +
		"No response for Shutdown-Daemons command to local master\nSent \"Shutdown-Daemons\" command to local master\n"
	gone := "No response for Shutdown-Daemons command to local master\nSent \"Shutdown-Daemons\" command to local master\n"
	for _, c := range []struct {
		name string
		r    restarting
		ran  string // after condor_off
		says string // first
		out  string // the last line
	}{
		{"drained", restarting{seen: 3, answer: drained}, "sleep 1\nsleep 1\n", "HTCondor drains the startd", "HTCondor stopped"},
		{"without a startd", restarting{seen: 1, answer: gone}, "", "HTCondor stopped", "HTCondor stopped"},
		{"refused", restarting{seen: 3, answer: denied}, "pkill -TERM -U root -x condor_master\nsleep 1\n",
			`HTCondor did not take the drain, and is stopped: ERROR SECMAN:2010:Received "DENIED" from server`, "HTCondor stopped"},
		{"an answer that is not success", restarting{seen: 2, answer: "\tSuccess = false\n"}, "pkill -TERM -U root -x condor_master\n",
			"HTCondor did not take the drain", "HTCondor stopped"},
		{"never stopping", restarting{seen: 1000, answer: drained}, strings.Repeat("sleep 1\n", 120) + "pkill -QUIT -U root -x condor_master\n",
			"HTCondor drains the startd", "HTCondor did not stop within two minutes, and is ended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMac(t)
			out, ok, ran := m.restart(c.r)
			want := off + m.root + "/opt/htc-mac/etc/condor_config\n" + c.ran
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if !ok || ran != want || !strings.HasPrefix(lines[0], c.says) || lines[len(lines)-1] != c.out {
				t.Errorf("succeeded %t\n%s\nthe stubs ran:\n%s\nwant:\n%s", ok, out, ran, want)
			}
		})
	}
	// Without HTCondor there is nothing to do.
	m := newMac(t)
	if out, ok, ran := m.restart(restarting{answer: drained}); !ok || ran != "" || out != "" {
		t.Errorf("without HTCondor: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
}

// Without HTC_MAC_JOBS_DISK_MB, with 0 or with the size that it has, the jobs'
// volume stays as it is.
func TestStartCondorKeepsTheJobsVolume(t *testing.T) {
	for _, settings := range []string{"", "HTC_MAC_JOBS_DISK_MB = 0\n", "HTC_MAC_JOBS_DISK_MB = 1000\n", "MEMORY = 4096\n"} {
		m := newMac(t)
		m.guard()
		m.write(m.root+"/settings", "UserListed = True\n"+settings, 0o644)
		out, ok, ran := m.run("start-condor")
		if !ok || strings.Contains(ran, "deleteVolume") || strings.Contains(ran, "addVolume") || !strings.Contains(ran, "condor_master") {
			t.Errorf("with %q: succeeded %t\n%s\nthe stubs ran:\n%s", settings, ok, out, ran)
		}
	}
}

// With another size, start-condor unmounts the jobs' volume, makes it anew with
// that quota, and mounts the new one.
func TestStartCondorMakesTheJobsVolumeAnew(t *testing.T) {
	needPlutil(t)
	m := newMac(t)
	m.guard()
	m.volume(oldVolume, "HTCJobs", m.root+"/private/var/htc-mac/execute", 1000*mib)
	m.write(m.root+"/settings", "HTC_MAC_JOBS_DISK_MB = 2048\n", 0o644)
	// Unmounted, the volume is not in mount's list.
	m.write(m.stubs+"/mount", "#!/bin/sh\n[ -e "+m.root+"/mounted ] && echo \"/dev/disk3s9 on "+m.root+
		"/private/var/htc-mac/execute (apfs, local, nodev, nosuid, journaled, nobrowse, protect)\"\nexit 0\n", 0o755)
	m.write(m.stubs+"/diskutil", strings.Replace(m.readStub("diskutil"), "case ",
		"[ \"$1\" = mount ] && touch "+m.root+"/mounted\ncase ", 1), 0o755)
	out, ok, ran := m.run("start-condor")
	steps := []string{
		"diskutil unmount " + oldVolume + "\n",
		"diskutil apfs deleteVolume " + oldVolume + "\n",
		"diskutil apfs addVolume disk3 APFS HTCJobs -quota 2147483648B -nomount\n",
		"diskutil mount nobrowse -mountOptions nosuid,nodev,owners -mountPoint " + m.root + "/private/var/htc-mac/execute " + newVolume + "\n",
		"condor_master",
	}
	at := 0
	for _, step := range steps {
		i := strings.Index(ran[at:], step)
		if i < 0 {
			t.Fatalf("start-condor did not run %q after what came before; succeeded %t\n%s\nthe stubs ran:\n%s", step, ok, out, ran)
		}
		at += i + len(step)
	}
	if b, err := os.ReadFile(m.root + "/opt/htc-mac/etc/volume"); err != nil || string(b) != newVolume+"\n" {
		t.Errorf("the package's record of the jobs' volume is %q, %v; want %s", b, err, newVolume)
	}
}

// A volume in use, or one that is not the jobs' volume, stays as it is, and
// HTCondor starts with it.
func TestStartCondorLeavesAVolumeItCannotMakeAnew(t *testing.T) {
	needPlutil(t)
	for _, c := range []struct{ name, why string }{{"HTCJobs", "in use"}, {"Macintosh HD", "not HTCJobs"}} {
		m := newMac(t)
		m.guard()
		m.volume(oldVolume, c.name, m.root+"/private/var/htc-mac/execute", 1000*mib)
		m.write(m.root+"/settings", "HTC_MAC_JOBS_DISK_MB = 2048\n", 0o644)
		m.write(m.root+"/busy", "", 0o644)
		out, ok, ran := m.run("start-condor")
		if !ok || strings.Contains(ran, "deleteVolume") || strings.Contains(ran, "addVolume") ||
			!strings.Contains(out, c.why) || !strings.Contains(ran, "condor_master") {
			t.Errorf("with the volume %q: succeeded %t\n%s\nthe stubs ran:\n%s", c.name, ok, out, ran)
		}
	}
}

// Where the recorded volume is gone, jobs-volume makes one with a third of the
// free disk, or with the size that the settings ask for.
func TestJobsVolumeMakesAMissingVolume(t *testing.T) {
	needPlutil(t)
	for settings, quota := range map[string]string{"": "10485760000B", "HTC_MAC_JOBS_DISK_MB = 512\n": "536870912B"} {
		m := newMac(t)
		m.write(m.root+"/settings", settings, 0o644)
		if err := os.Remove(m.root + "/disks/info-" + oldVolume); err != nil {
			t.Fatal(err)
		}
		out, ok, ran := m.run("jobs-volume")
		if want := "diskutil apfs addVolume disk3 APFS HTCJobs -quota " + quota + " -nomount\n"; !ok || !strings.Contains(ran, want) ||
			strings.Contains(ran, "deleteVolume") {
			t.Errorf("with %q: succeeded %t, want %q\n%s\nthe stubs ran:\n%s", settings, ok, want, out, ran)
		}
		if b, err := os.ReadFile(m.root + "/opt/htc-mac/etc/volume"); err != nil || string(b) != newVolume+"\n" {
			t.Errorf("with %q: the package's record of the jobs' volume is %q, %v", settings, b, err)
		}
	}
}

// Time Machine leaves the mounted jobs' volume out; HTCondor starts if it
// cannot, and the output says so.
func TestStartCondorKeepsTheJobsVolumeFromTimeMachine(t *testing.T) {
	m := newMac(t)
	m.guard()
	out, ok, ran := m.run("start-condor")
	exclude := "tmutil addexclusion -v " + m.root + "/private/var/htc-mac/execute\n"
	i, j := strings.Index(ran, exclude), strings.Index(ran, "condor_master")
	if !ok || i < 0 || j < i {
		t.Fatalf("start-condor did not leave the jobs' volume out of Time Machine before HTCondor started:\n%s\nthe stubs ran:\n%s", out, ran)
	}
	m.write(m.stubs+"/tmutil", "#!/bin/sh\nexit 1\n", 0o755)
	out, ok, ran = m.run("start-condor")
	if !ok || !strings.Contains(out, "Time Machine may keep copies") || !strings.Contains(ran, "condor_master") {
		t.Errorf("with tmutil failing: succeeded %t\n%s\nthe stubs ran:\n%s", ok, out, ran)
	}
}

// The installer makes the jobs' volume with jobs-volume, as start-condor does.
func TestPostinstallMakesTheJobsVolume(t *testing.T) {
	data, err := os.ReadFile("scripts/postinstall")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "\n/opt/htc-mac/libexec/jobs-volume\n") || strings.Contains(text, "addVolume") {
		t.Error("postinstall does not make the jobs' volume with jobs-volume alone")
	}
}

// needPlutil skips a test that reads property lists with macOS's plutil.
func needPlutil(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("plutil"); err != nil {
		t.Skip("needs macOS's plutil")
	}
}

func (m *mac) readStub(name string) string {
	m.t.Helper()
	b, err := os.ReadFile(m.stubs + "/" + name) //nolint:gosec // the test's own file
	if err != nil {
		m.t.Fatal(err)
	}
	return string(b)
}
