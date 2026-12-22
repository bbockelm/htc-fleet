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
	ole32                = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")

	// The Network List Manager, and its INetworkCostManager (netlistmgr.h).
	clsidNetworkListManager = windows.GUID{Data1: 0xDCB00C01, Data2: 0x570F, Data3: 0x4A9B,
		Data4: [8]byte{0x8D, 0x69, 0x19, 0x9F, 0xDB, 0xA5, 0x72, 0x3B}}
	iidNetworkCostManager = windows.GUID{Data1: 0xDCB00008, Data2: 0x570F, Data3: 0x4A9B,
		Data4: [8]byte{0x8D, 0x69, 0x19, 0x9F, 0xDB, 0xA5, 0x72, 0x3B}}
)

const clsctxAll = 0x17 // CLSCTX_INPROC_SERVER | CLSCTX_INPROC_HANDLER | CLSCTX_LOCAL_SERVER | CLSCTX_REMOTE_SERVER

// comObject is a COM interface: a pointer to its table of methods, which
// begins with IUnknown's.
type comObject struct{ vtbl *costManagerVtbl }

type costManagerVtbl struct {
	QueryInterface, AddRef, Release                     uintptr
	GetCost, GetDataPlanStatus, SetDestinationAddresses uintptr
}

func (o *comObject) release() {
	_, _, _ = syscall.SyscallN(o.vtbl.Release, uintptr(unsafe.Pointer(o)))
}

// withCOM runs f on a thread of its own in COM's multithreaded apartment.
func withCOM(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	switch err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); {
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

// networkCost is the cost of the PC's connections as a whole, as
// NLM_CONNECTION_COST flags.
func networkCost() (cost uint32, err error) {
	err = withCOM(func() error {
		m, err := coCreate(&clsidNetworkListManager, &iidNetworkCostManager, clsctxAll)
		if err != nil {
			return fmt.Errorf("the Network List Manager: %w", err)
		}
		defer m.release()
		// With no address, the cost of the machine's connections as a whole.
		hr, _, _ := syscall.SyscallN(m.vtbl.GetCost, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(&cost)), 0)
		if int32(hr) < 0 { //nolint:gosec // an HRESULT
			return fmt.Errorf("the network's cost: %w", syscall.Errno(hr))
		}
		return nil
	})
	return cost, err
}

// networkMetered says whether the PC's network is metered.
func networkMetered() (bool, error) {
	cost, err := networkCost()
	return wsl.MeteredCost(cost), err
}
