//go:build windows

package winsvc

import (
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"

	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// readHost reads Windows' IPv4 routes and addresses.
func readHost() (wsl.Host, error) {
	rows, err := winipcfg.GetIPForwardTable2(windows.AF_INET)
	if err != nil {
		return wsl.Host{}, fmt.Errorf("GetIpForwardTable2: %w", err)
	}
	type iface struct {
		hardware, up bool
		metric       uint32
	}
	ifaces := map[winipcfg.LUID]iface{}
	look := func(luid winipcfg.LUID) iface {
		if i, ok := ifaces[luid]; ok {
			return i
		}
		var i iface
		if row, err := luid.Interface(); err == nil {
			i.hardware = row.InterfaceAndOperStatusFlags&winipcfg.IAOSFHardwareInterface != 0
			i.up = row.OperStatus == winipcfg.IfOperStatusUp
		}
		if ip, err := luid.IPInterface(windows.AF_INET); err == nil {
			i.metric = ip.Metric
		}
		ifaces[luid] = i
		return i
	}
	routes := make([]wsl.Route, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		f := look(r.InterfaceLUID)
		routes = append(routes, wsl.Route{Prefix: r.DestinationPrefix.Prefix(), NextHop: r.NextHop.Addr(),
			Metric: r.Metric + f.metric, Hardware: f.hardware, Up: f.up})
	}
	addrRows, err := winipcfg.GetUnicastIPAddressTable(windows.AF_INET)
	if err != nil {
		return wsl.Host{}, fmt.Errorf("GetUnicastIpAddressTable: %w", err)
	}
	addrs := make([]netip.Addr, 0, len(addrRows))
	for i := range addrRows {
		addrs = append(addrs, addrRows[i].Address.Addr())
	}
	return wsl.HostFrom(routes, addrs, "nat"), nil
}

// watchHost calls changed whenever Windows' routes or addresses change.
// The returned function stops it.
func watchHost(changed func()) (func(), error) {
	rc, err := winipcfg.RegisterRouteChangeCallback(func(winipcfg.MibNotificationType, *winipcfg.MibIPforwardRow2) { changed() })
	if err != nil {
		return nil, err
	}
	ac, err := winipcfg.RegisterUnicastAddressChangeCallback(func(winipcfg.MibNotificationType, *winipcfg.MibUnicastIPAddressRow) {
		changed()
	})
	if err != nil {
		_ = rc.Unregister()
		return nil, err
	}
	return func() { _ = rc.Unregister(); _ = ac.Unregister() }, nil
}

// vmProcesses are the processes that run WSL's virtual machine, whose
// processor time is the jobs', not the owner's.
var vmProcesses = []string{"vmmem", "vmmemwsl", "vmwp.exe", "vmcompute.exe", "wslservice.exe", "wslhost.exe", "wsl.exe"}

// loadMeter measures how many processors Windows keeps busy outside the
// virtual machine.
type loadMeter struct {
	last     time.Time
	lastBusy uint64 // all processors' busy time, 100 ns
	lastVM   map[uint32]uint64
}

// measure returns the load since the last call, or -1 the first time and
// when it cannot be told.
func (m *loadMeter) measure(now time.Time) float64 {
	idle, kernel, user, err := systemTimes()
	if err != nil {
		return -1
	}
	busy := kernel + user - idle // kernel time includes idle time
	vm := vmTimes()
	defer func() { m.last, m.lastBusy, m.lastVM = now, busy, vm }()
	if m.last.IsZero() || busy < m.lastBusy {
		return -1
	}
	var vmDelta uint64
	for pid, t := range vm {
		if before, ok := m.lastVM[pid]; ok && t >= before {
			vmDelta += t - before
		}
	}
	elapsed := now.Sub(m.last).Seconds()
	if elapsed <= 0 {
		return -1
	}
	owner := float64(busy-m.lastBusy) - float64(vmDelta)
	return max(0, owner/1e7/elapsed)
}

// vmTimes are the processor times of the virtual machine's processes.
func vmTimes() map[uint32]uint64 {
	out := map[uint32]uint64{}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := strings.ToLower(windows.UTF16ToString(e.ExeFile[:]))
		found := false
		for _, v := range vmProcesses {
			if name == v || strings.HasPrefix(name, "vmmem") {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			continue
		}
		var c, x, k, u windows.Filetime
		if windows.GetProcessTimes(h, &c, &x, &k, &u) == nil {
			out[e.ProcessID] = ft(k) + ft(u)
		}
		_ = windows.CloseHandle(h)
	}
	return out
}

// readMachine is what Windows knows of the PC.
func readMachine(reportingKey string) wsl.Machine {
	m := wsl.Machine{ReportingKey: reportingKey}
	m.Hostname, _ = os.Hostname()
	if raw, err := firmwareTable(); err == nil {
		m.Manufacturer, m.Model, m.Serial, _ = wsl.ParseSMBIOS(raw)
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		build, _, _ := k.GetStringValue("CurrentBuild")
		ubr, _, _ := k.GetIntegerValue("UBR")
		m.WindowsBuild = fmt.Sprintf("%s.%d", build, ubr)
		_ = k.Close()
	}
	return m
}
