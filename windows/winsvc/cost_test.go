//go:build windows

package winsvc

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// WinRT answers through the method tables and GUIDs in cost.go. A machine
// without a connection to the internet has no profile, and a cost of 0.
func TestConnectionCost(t *testing.T) {
	cost, err := connectionCost()
	if err != nil {
		t.Fatal(err)
	}
	if cost == 0 {
		t.Log("no connection to the internet")
	} else {
		t.Logf("cost %#x", cost)
	}
}

// Slots of INetworkInformationStatics and of IVectorView<T>
// (windows.foundation.collections.idl), for the test only.
const (
	slotGetConnectionProfiles = 6
	slotVectorGetAt           = 6
	slotVectorSize            = 7
)

// Every connection profile, whether or not it reaches the internet, answers
// what it costs.
func TestEveryConnectionCost(t *testing.T) {
	err := withCOM(windows.COINIT_MULTITHREADED, func() error {
		info, err := activationFactory(networkInformationClassName, &iidNetworkInformationStatics)
		if err != nil {
			return err
		}
		defer info.release()
		profiles, err := info.getObject(slotGetConnectionProfiles)
		if err == nil && profiles == nil {
			err = errors.New("no list")
		}
		if err != nil {
			return fmt.Errorf("the connection profiles: %w", err)
		}
		defer profiles.release()
		var n uint32
		if err := profiles.call(slotVectorSize, uintptr(unsafe.Pointer(&n))); err != nil {
			return fmt.Errorf("how many profiles: %w", err)
		}
		if n == 0 {
			return errors.New("no connection profiles")
		}
		for i := range n {
			p, err := profiles.getObject(slotVectorGetAt, uintptr(i))
			if err == nil && p == nil {
				err = errors.New("none")
			}
			if err != nil {
				return fmt.Errorf("profile %d: %w", i, err)
			}
			cost, err := profileCost(p)
			p.release()
			if err != nil {
				return fmt.Errorf("profile %d: %w", i, err)
			}
			t.Logf("profile %d of %d: cost %#x, metered %v", i, n, cost, wsl.MeteredCost(cost))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// verNTWorkstation is VER_NT_WORKSTATION, the product type of a Windows
// that is not a server.
const verNTWorkstation = 1

// The Network List Manager answers through the method table and GUIDs in
// cost.go. Any machine with a network has a cost other than unknown.
// Windows Server's Network List Manager may lack INetworkCostManager.
func TestNetworkCost(t *testing.T) {
	cost, err := networkCost()
	if err != nil {
		describeNetworkListManager(t)
		if product := windows.RtlGetVersion().ProductType; errors.Is(err, syscall.Errno(windows.E_NOINTERFACE)) && product != verNTWorkstation {
			t.Skipf("E_NOINTERFACE on Windows Server (product type %d): %v", product, err)
		}
		t.Fatal(err)
	}
	t.Logf("cost %#x", cost)
	if cost == 0 {
		t.Error("the cost is unknown")
	}
}

func hresult(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Sprintf("%#x %v", uint32(errno), err)
	}
	if err != nil {
		return err.Error()
	}
	return "S_OK"
}

// describeNetworkListManager logs what can be seen of the class and its
// service, and what each way of reaching INetworkCostManager answers.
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
		model, _, merr := k.GetStringValue("ThreadingModel")
		t.Logf(`HKCR\%s%s: (default) %q %v, AppID %q %v, ThreadingModel %q %v`, key, sub, def, derr, appID, aerr, model, merr)
		_ = k.Close()
	}
	iface := `Interface\` + iidNetworkCostManager.String() + `\ProxyStubClsid32`
	if k, err := registry.OpenKey(registry.CLASSES_ROOT, iface, registry.QUERY_VALUE); err != nil {
		t.Logf(`HKCR\%s: %v`, iface, err)
	} else {
		v, _, err := k.GetStringValue("")
		t.Logf(`HKCR\%s: %q %v`, iface, v, err)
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
	for _, apartment := range []struct {
		name string
		init uint32
	}{{"STA", windows.COINIT_APARTMENTTHREADED}, {"MTA", windows.COINIT_MULTITHREADED}} {
		for _, iid := range []struct {
			name string
			id   *windows.GUID
		}{{"INetworkCostManager", &iidNetworkCostManager}, {"INetworkListManager", &iidNetworkListManager}} {
			for _, c := range []struct {
				name    string
				context uintptr
			}{{"CLSCTX_INPROC_SERVER", 0x1}, {"CLSCTX_LOCAL_SERVER", 0x4}, {"CLSCTX_ALL", clsctxAll}} {
				var query error
				err := withCOM(apartment.init, func() error {
					o, err := coCreate(&clsidNetworkListManager, iid.id, c.context)
					if err != nil {
						return err
					}
					defer o.release()
					q, qerr := o.query(&iidNetworkCostManager)
					if qerr == nil {
						q.release()
					}
					query = qerr
					return nil
				})
				t.Logf("%s: CoCreateInstance(%s, %s): %s", apartment.name, iid.name, c.name, hresult(err))
				if err == nil {
					t.Logf("%s:   QueryInterface(INetworkCostManager): %s", apartment.name, hresult(query))
				}
			}
		}
	}
}
