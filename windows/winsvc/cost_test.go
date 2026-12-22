//go:build windows

package winsvc

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"
)

// The Network List Manager answers through the method table and GUIDs in
// cost.go. Any machine with a network has a cost other than unknown.
func TestNetworkCost(t *testing.T) {
	cost, err := networkCost()
	if err != nil {
		describeNetworkListManager(t)
	}
	if errors.Is(err, syscall.Errno(windows.REGDB_E_CLASSNOTREG)) {
		t.Skip("this Windows has no Network List Manager:", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cost %#x", cost)
	if cost == 0 {
		t.Error("the cost is unknown")
	}
}

// describeNetworkListManager logs what can be seen of the class and its
// service.
func describeNetworkListManager(t *testing.T) {
	t.Helper()
	key := `CLSID\` + clsidNetworkListManager.String()
	for _, sub := range []string{"", `\InprocServer32`, `\LocalServer32`} {
		k, err := registry.OpenKey(registry.CLASSES_ROOT, key+sub, registry.QUERY_VALUE)
		if err != nil {
			t.Logf(`HKCR\%s%s: %v`, key, sub, err)
			continue
		}
		def, _, derr := k.GetStringValue("")
		appID, _, aerr := k.GetStringValue("AppID")
		t.Logf(`HKCR\%s%s: (default) %q %v, AppID %q %v`, key, sub, def, derr, appID, aerr)
		_ = k.Close()
	}
	if m, err := mgr.Connect(); err != nil {
		t.Logf("the service manager: %v", err)
	} else {
		if s, err := m.OpenService("netprofm"); err != nil {
			t.Logf("netprofm: %v", err)
		} else {
			st, serr := s.Query()
			c, cerr := s.Config()
			t.Logf("netprofm: state %d %v, start type %d %v", st.State, serr, c.StartType, cerr)
			_ = s.Close()
		}
		_ = m.Disconnect()
	}
	iidNetworkListManager := windows.GUID{Data1: 0xDCB00000, Data2: 0x570F, Data3: 0x4A9B,
		Data4: [8]byte{0x8D, 0x69, 0x19, 0x9F, 0xDB, 0xA5, 0x72, 0x3B}}
	for _, iid := range []struct {
		name string
		id   *windows.GUID
	}{{"INetworkCostManager", &iidNetworkCostManager}, {"INetworkListManager", &iidNetworkListManager}} {
		for _, c := range []struct {
			name    string
			context uintptr
		}{{"CLSCTX_INPROC_SERVER", 0x1}, {"CLSCTX_LOCAL_SERVER", 0x4}, {"CLSCTX_ALL", clsctxAll}} {
			err := withCOM(func() error {
				o, err := coCreate(&clsidNetworkListManager, iid.id, c.context)
				if err == nil {
					o.release()
				}
				return err
			})
			var errno syscall.Errno
			hr := "S_OK"
			if errors.As(err, &errno) {
				hr = fmt.Sprintf("%#x", uint32(errno))
			}
			t.Logf("CoCreateInstance(%s, %s): %s %v", iid.name, c.name, hr, err)
		}
	}
}
