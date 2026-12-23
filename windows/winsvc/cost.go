//go:build windows

package winsvc

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/bbockelm/htc-fleet/windows/wsl"
)

var (
	ole32                       = windows.NewLazySystemDLL("ole32.dll")
	combase                     = windows.NewLazySystemDLL("combase.dll")
	procCoCreateInstance        = ole32.NewProc("CoCreateInstance")
	procRoGetActivationFactory  = combase.NewProc("RoGetActivationFactory")
	procWindowsCreateString     = combase.NewProc("WindowsCreateString")
	procWindowsDeleteString     = combase.NewProc("WindowsDeleteString")
	networkInformationClassName = "Windows.Networking.Connectivity.NetworkInformation"

	// The Network List Manager, its INetworkListManager, and its
	// INetworkCostManager (netlistmgr.idl).
	clsidNetworkListManager = windows.GUID{Data1: 0xDCB00C01, Data2: 0x570F, Data3: 0x4A9B,
		Data4: [8]byte{0x8D, 0x69, 0x19, 0x9F, 0xDB, 0xA5, 0x72, 0x3B}}
	iidNetworkListManager = windows.GUID{Data1: 0xDCB00000, Data2: 0x570F, Data3: 0x4A9B,
		Data4: [8]byte{0x8D, 0x69, 0x19, 0x9F, 0xDB, 0xA5, 0x72, 0x3B}}
	iidNetworkCostManager = windows.GUID{Data1: 0xDCB00008, Data2: 0x570F, Data3: 0x4A9B,
		Data4: [8]byte{0x8D, 0x69, 0x19, 0x9F, 0xDB, 0xA5, 0x72, 0x3B}}

	// INetworkInformationStatics (windows.networking.connectivity.idl).
	iidNetworkInformationStatics = windows.GUID{Data1: 0x5074F851, Data2: 0x950D, Data3: 0x4165,
		Data4: [8]byte{0x9C, 0x15, 0x36, 0x56, 0x19, 0x48, 0x1E, 0xEA}}
)

const clsctxAll = 0x17 // CLSCTX_INPROC_SERVER | CLSCTX_INPROC_HANDLER | CLSCTX_LOCAL_SERVER | CLSCTX_REMOTE_SERVER

// Slots in the tables of methods. Every table begins with IUnknown's;
// WinRT's go on with IInspectable's three.
const (
	slotQueryInterface = 0
	slotRelease        = 2
	// INetworkCostManager
	slotGetCost = 3
	// INetworkInformationStatics
	slotGetInternetConnectionProfile = 7
	// IConnectionProfile
	slotGetConnectionCost = 9
	// IConnectionCost
	slotNetworkCostType      = 6
	slotRoaming              = 7
	slotOverDataLimit        = 8
	slotApproachingDataLimit = 9
)

// comObject is a COM interface: a pointer to its table of methods. Only the
// slots that the interface has may be read.
type comObject struct{ vtbl *[16]uintptr }

// call calls the method in the slot, with the object first. A failed
// HRESULT is the error.
func (o *comObject) call(slot int, args ...uintptr) error {
	hr, _, _ := syscall.SyscallN(o.vtbl[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(hr) < 0 { //nolint:gosec // an HRESULT
		return syscall.Errno(hr)
	}
	return nil
}

func (o *comObject) release() { _ = o.call(slotRelease) }

// getObject calls a method whose last argument receives an interface. The
// interface is nil, without an error, if the method gave none. The caller
// releases it.
func (o *comObject) getObject(slot int, args ...uintptr) (*comObject, error) {
	var q *comObject
	err := o.call(slot, append(args, uintptr(unsafe.Pointer(&q)))...)
	return q, err
}

// query asks the object for another of its interfaces. The caller releases
// it.
func (o *comObject) query(iid *windows.GUID) (*comObject, error) {
	q, err := o.getObject(slotQueryInterface, uintptr(unsafe.Pointer(iid)))
	if err == nil && q == nil {
		err = syscall.Errno(windows.E_NOINTERFACE)
	}
	return q, err
}

// getBool calls a WinRT getter of a boolean, which is one byte.
func (o *comObject) getBool(slot int) (bool, error) {
	var b byte
	err := o.call(slot, uintptr(unsafe.Pointer(&b)))
	return b != 0, err
}

// withCOM runs f on a thread of its own in a COM apartment:
// windows.COINIT_APARTMENTTHREADED or windows.COINIT_MULTITHREADED.
func withCOM(apartment uint32, f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	switch err := windows.CoInitializeEx(0, apartment); {
	case err == nil, errors.Is(err, syscall.Errno(windows.S_FALSE)):
		defer windows.CoUninitialize()
	case errors.Is(err, syscall.Errno(windows.RPC_E_CHANGED_MODE)):
		// The thread has COM already.
	default:
		return fmt.Errorf("CoInitializeEx: %w", err)
	}
	return f()
}

// coCreate makes an object of the class with the interface iid. The caller
// releases it.
func coCreate(clsid, iid *windows.GUID, context uintptr) (*comObject, error) {
	var o *comObject
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(clsid)), 0, context,
		uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&o)))
	if int32(hr) < 0 || o == nil { //nolint:gosec // an HRESULT
		return nil, syscall.Errno(hr)
	}
	return o, nil
}

// activationFactory returns the factory of a WinRT class with the interface
// iid. The caller releases it.
func activationFactory(class string, iid *windows.GUID) (*comObject, error) {
	name, err := windows.UTF16FromString(class)
	if err != nil {
		return nil, err
	}
	var hstring uintptr
	hr, _, _ := procWindowsCreateString.Call(uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)-1), uintptr(unsafe.Pointer(&hstring)))
	if int32(hr) < 0 { //nolint:gosec // an HRESULT
		return nil, fmt.Errorf("WindowsCreateString: %w", syscall.Errno(hr))
	}
	defer func() { _, _, _ = procWindowsDeleteString.Call(hstring) }()
	var f *comObject
	hr, _, _ = procRoGetActivationFactory.Call(hstring, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&f)))
	if int32(hr) < 0 || f == nil { //nolint:gosec // an HRESULT
		return nil, fmt.Errorf("RoGetActivationFactory: %w", syscall.Errno(hr))
	}
	return f, nil
}

// connectionCost is the cost of the connection to the internet, from WinRT's
// NetworkInformation, as NLM_CONNECTION_COST flags. Without a connection to
// the internet it is 0.
func connectionCost() (cost uint32, err error) {
	err = withCOM(windows.COINIT_MULTITHREADED, func() error {
		info, err := activationFactory(networkInformationClassName, &iidNetworkInformationStatics)
		if err != nil {
			return fmt.Errorf("NetworkInformation: %w", err)
		}
		defer info.release()
		profile, err := info.getObject(slotGetInternetConnectionProfile)
		if err != nil {
			return fmt.Errorf("the internet's connection profile: %w", err)
		}
		if profile == nil {
			return nil
		}
		defer profile.release()
		cost, err = profileCost(profile)
		return err
	})
	return cost, err
}

// profileCost is the cost of a WinRT IConnectionProfile, as
// NLM_CONNECTION_COST flags.
func profileCost(profile *comObject) (uint32, error) {
	c, err := profile.getObject(slotGetConnectionCost)
	if err == nil && c == nil {
		err = errors.New("none")
	}
	if err != nil {
		return 0, fmt.Errorf("the connection's cost: %w", err)
	}
	defer c.release()
	var kind uint32
	err = c.call(slotNetworkCostType, uintptr(unsafe.Pointer(&kind)))
	roaming, rerr := c.getBool(slotRoaming)
	over, oerr := c.getBool(slotOverDataLimit)
	near, nerr := c.getBool(slotApproachingDataLimit)
	if err = errors.Join(err, rerr, oerr, nerr); err != nil {
		return 0, fmt.Errorf("the connection's cost: %w", err)
	}
	return wsl.ConnectionCost(kind, roaming, over, near), nil
}

// costManager makes a Network List Manager and asks it for its
// INetworkCostManager. The caller releases it.
func costManager() (*comObject, error) {
	list, err := coCreate(&clsidNetworkListManager, &iidNetworkListManager, clsctxAll)
	if err != nil {
		return nil, fmt.Errorf("the Network List Manager: %w", err)
	}
	defer list.release()
	m, err := list.query(&iidNetworkCostManager)
	if err != nil {
		return nil, fmt.Errorf("the Network List Manager's costs: %w", err)
	}
	return m, nil
}

// networkCost is the cost of the PC's connections as a whole, from the
// Network List Manager, as NLM_CONNECTION_COST flags.
func networkCost() (cost uint32, err error) {
	err = withCOM(windows.COINIT_APARTMENTTHREADED, func() error {
		m, err := costManager()
		if err != nil {
			return err
		}
		defer m.release()
		// With no address, the cost of the machine's connections as a whole.
		if err := m.call(slotGetCost, uintptr(unsafe.Pointer(&cost)), 0); err != nil {
			return fmt.Errorf("the network's cost: %w", err)
		}
		return nil
	})
	return cost, err
}

// networkMetered says whether the PC's network is metered: as WinRT says,
// or if it cannot, as the Network List Manager does.
func networkMetered() (bool, error) {
	cost, err := connectionCost()
	if err != nil {
		var nerr error
		if cost, nerr = networkCost(); nerr != nil {
			return false, errors.Join(err, nerr)
		}
	}
	return wsl.MeteredCost(cost), nil
}
