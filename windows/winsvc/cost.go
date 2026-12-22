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

const clsctxAll = 0x17

// costManager is an INetworkCostManager: a pointer to its table of methods.
type costManager struct{ vtbl *costManagerVtbl }

type costManagerVtbl struct {
	QueryInterface, AddRef, Release                     uintptr
	GetCost, GetDataPlanStatus, SetDestinationAddresses uintptr
}

// networkCost is the cost of the PC's connections as a whole, as
// NLM_CONNECTION_COST flags.
func networkCost() (uint32, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	switch err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); {
	case err == nil, errors.Is(err, syscall.Errno(windows.S_FALSE)):
		defer windows.CoUninitialize()
	case errors.Is(err, syscall.Errno(windows.RPC_E_CHANGED_MODE)):
		// The thread has COM already.
	default:
		return 0, fmt.Errorf("CoInitializeEx: %w", err)
	}
	var m *costManager
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidNetworkListManager)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidNetworkCostManager)), uintptr(unsafe.Pointer(&m)))
	if int32(hr) < 0 || m == nil { //nolint:gosec // an HRESULT
		return 0, fmt.Errorf("the Network List Manager: %w", syscall.Errno(hr))
	}
	defer func() { _, _, _ = syscall.SyscallN(m.vtbl.Release, uintptr(unsafe.Pointer(m))) }()
	var cost uint32
	// With no address, the cost of the machine's connections as a whole.
	hr, _, _ = syscall.SyscallN(m.vtbl.GetCost, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(&cost)), 0)
	if int32(hr) < 0 { //nolint:gosec // an HRESULT
		return 0, fmt.Errorf("the network's cost: %w", syscall.Errno(hr))
	}
	return cost, nil
}

// networkMetered says whether the PC's network is metered.
func networkMetered() (bool, error) {
	cost, err := networkCost()
	return wsl.MeteredCost(cost), err
}
