//go:build windows

// Package winsvc is htc-wsl on Windows: the service, the helper in each
// session, setting up the htc-fleet account and distribution, and the
// commands that people run.
package winsvc

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Calls that golang.org/x/sys/windows lacks.
var (
	advapi32 = windows.NewLazySystemDLL("advapi32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	netapi32 = windows.NewLazySystemDLL("netapi32.dll")
	user32   = windows.NewLazySystemDLL("user32.dll")
	userenv  = windows.NewLazySystemDLL("userenv.dll")
	wtsapi32 = windows.NewLazySystemDLL("wtsapi32.dll")
	wslapi   = windows.NewLazySystemDLL("wslapi.dll")

	procLogonUserW                  = advapi32.NewProc("LogonUserW")
	procLsaOpenPolicy               = advapi32.NewProc("LsaOpenPolicy")
	procLsaAddAccountRights         = advapi32.NewProc("LsaAddAccountRights")
	procLsaRemoveAccountRights      = advapi32.NewProc("LsaRemoveAccountRights")
	procLsaClose                    = advapi32.NewProc("LsaClose")
	procLsaNtStatusToWinError       = advapi32.NewProc("LsaNtStatusToWinError")
	procGetSystemTimes              = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx        = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemPowerStatus        = kernel32.NewProc("GetSystemPowerStatus")
	procPowerCreateRequest          = kernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest             = kernel32.NewProc("PowerSetRequest")
	procPowerClearRequest           = kernel32.NewProc("PowerClearRequest")
	procGetTickCount64              = kernel32.NewProc("GetTickCount64")
	procGetNamedPipeClientSessionID = kernel32.NewProc("GetNamedPipeClientSessionId")
	procGetSystemFirmwareTable      = kernel32.NewProc("GetSystemFirmwareTable")
	procNetUserAdd                  = netapi32.NewProc("NetUserAdd")
	procNetUserSetInfo              = netapi32.NewProc("NetUserSetInfo")
	procNetUserDel                  = netapi32.NewProc("NetUserDel")
	procNetUserGetLocalGroups       = netapi32.NewProc("NetUserGetLocalGroups")
	procGetLastInputInfo            = user32.NewProc("GetLastInputInfo")
	procGetProcessWindowStation     = user32.NewProc("GetProcessWindowStation")
	procGetThreadDesktop            = user32.NewProc("GetThreadDesktop")
	procGetUserObjectInformationW   = user32.NewProc("GetUserObjectInformationW")
	procIsProcessInJob              = kernel32.NewProc("IsProcessInJob")
	procLoadUserProfileW            = userenv.NewProc("LoadUserProfileW")
	procUnloadUserProfile           = userenv.NewProc("UnloadUserProfile")
	procDeleteProfileW              = userenv.NewProc("DeleteProfileW")
	procWTSQuerySessionInformationW = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWslConfigureDistribution    = wslapi.NewProc("WslConfigureDistribution")
)

const (
	logon32LogonBatch      = 4
	logon32ProviderDefault = 0
	powerRequestSystemReq  = 1
	userPrivUser           = 1
	ufScript               = 0x0001
	ufDontExpirePasswd     = 0x10000
	ufPasswdCantChange     = 0x0040
	nerrUserExists         = 2224
	wtsSessionInfoEx       = 25
	wtsSessionStateLock    = 0
	policyCreateAccount    = 0x10
	policyLookupNames      = 0x800
	rsmb                   = 0x52534D42 // 'RSMB'
	wslFlagsNone           = 0
	piNoUI                 = 0x1
	createNoWindow         = 0x08000000
	stillActive            = 259
)

func callErr(r1 uintptr, e error) error {
	if r1 != 0 {
		return nil
	}
	var errno windows.Errno
	if errors.As(e, &errno) && errno != 0 {
		return errno
	}
	return windows.ERROR_GEN_FAILURE
}

// logonUser logs an account on as a batch job.
func logonUser(user, password string) (windows.Token, error) {
	u, err := windows.UTF16PtrFromString(user)
	if err != nil {
		return 0, err
	}
	d, _ := windows.UTF16PtrFromString(".")
	p, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return 0, err
	}
	var token windows.Token
	r1, _, e := procLogonUserW.Call(uintptr(unsafe.Pointer(u)), uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(p)),
		logon32LogonBatch, logon32ProviderDefault, uintptr(unsafe.Pointer(&token)))
	if err := callErr(r1, e); err != nil {
		return 0, fmt.Errorf("LogonUser %s: %w", user, err)
	}
	return token, nil
}

type profileInfo struct {
	Size        uint32
	Flags       uint32
	UserName    *uint16
	ProfilePath *uint16
	DefaultPath *uint16
	ServerName  *uint16
	PolicyPath  *uint16
	Profile     windows.Handle
}

// loadProfile loads an account's profile, making it the first time. The
// returned function unloads it.
func loadProfile(token windows.Token, user string) (func(), error) {
	u, err := windows.UTF16PtrFromString(user)
	if err != nil {
		return nil, err
	}
	pi := profileInfo{Flags: piNoUI, UserName: u}
	pi.Size = uint32(unsafe.Sizeof(pi))
	r1, _, e := procLoadUserProfileW.Call(uintptr(token), uintptr(unsafe.Pointer(&pi)))
	if err := callErr(r1, e); err != nil {
		return nil, fmt.Errorf("LoadUserProfile %s: %w", user, err)
	}
	return func() { _, _, _ = procUnloadUserProfile.Call(uintptr(token), uintptr(pi.Profile)) }, nil
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// totalMemoryMB is the PC's memory.
func totalMemoryMB() (int, error) {
	m := memoryStatusEx{}
	m.Length = uint32(unsafe.Sizeof(m))
	r1, _, e := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m)))
	if err := callErr(r1, e); err != nil {
		return 0, err
	}
	return int(m.TotalPhys >> 20), nil
}

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

// onBattery says whether the PC runs on its battery.
func onBattery() (bool, error) {
	var s systemPowerStatus
	r1, _, e := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s)))
	if err := callErr(r1, e); err != nil {
		return false, err
	}
	return s.ACLineStatus == 0, nil
}

func tickCount64() uint64 {
	r1, _, _ := procGetTickCount64.Call()
	return uint64(r1)
}

type lastInputInfo struct {
	Size uint32
	Time uint32
}

// lastInput is the tick count of the last input in the caller's session.
func lastInput() (uint32, error) {
	li := lastInputInfo{Size: 8}
	r1, _, e := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&li)))
	if err := callErr(r1, e); err != nil {
		return 0, err
	}
	return li.Time, nil
}

// pipeClientSession is the session of a named pipe's client.
func pipeClientSession(h windows.Handle) (uint32, error) {
	var id uint32
	r1, _, e := procGetNamedPipeClientSessionID.Call(uintptr(h), uintptr(unsafe.Pointer(&id)))
	if err := callErr(r1, e); err != nil {
		return 0, err
	}
	return id, nil
}

// firmwareTable reads the SMBIOS table.
func firmwareTable() ([]byte, error) {
	n, _, e := procGetSystemFirmwareTable.Call(rsmb, 0, 0, 0)
	if n == 0 {
		return nil, callErr(0, e)
	}
	buf := make([]byte, n)
	m, _, e := procGetSystemFirmwareTable.Call(rsmb, 0, uintptr(unsafe.Pointer(&buf[0])), n)
	if m == 0 || m > n {
		return nil, callErr(0, e)
	}
	return buf[:m], nil
}

// powerRequest holds off sleep while it is set.
type powerRequest struct {
	h   windows.Handle
	set bool
}

type reasonContext struct {
	Version uint32
	Flags   uint32
	Reason  *uint16
}

func newPowerRequest(reason string) (*powerRequest, error) {
	r, err := windows.UTF16PtrFromString(reason)
	if err != nil {
		return nil, err
	}
	rc := reasonContext{Version: 0, Flags: 1, Reason: r} // POWER_REQUEST_CONTEXT_SIMPLE_STRING
	h, _, e := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&rc)))
	if windows.Handle(h) == windows.InvalidHandle {
		return nil, callErr(0, e)
	}
	return &powerRequest{h: windows.Handle(h)}, nil
}

// hold sets or clears the request.
func (p *powerRequest) hold(on bool) error {
	if on == p.set {
		return nil
	}
	proc := procPowerClearRequest
	if on {
		proc = procPowerSetRequest
	}
	r1, _, e := proc.Call(uintptr(p.h), powerRequestSystemReq)
	if err := callErr(r1, e); err != nil {
		return err
	}
	p.set = on
	return nil
}

type fileTime = windows.Filetime

func ft(f fileTime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }

// systemTimes are the processors' idle, kernel and user time, in 100 ns.
func systemTimes() (idle, kernel, user uint64, err error) {
	var i, k, u fileTime
	r1, _, e := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	if err := callErr(r1, e); err != nil {
		return 0, 0, 0, err
	}
	return ft(i), ft(k), ft(u), nil
}

// wtsInfoEx is WTSINFOEXW at level 1.
type wtsInfoEx struct {
	Level                   uint32
	_                       uint32
	SessionID               uint32
	SessionState            int32
	SessionFlags            int32
	WinStationName          [33]uint16
	UserName                [21]uint16
	DomainName              [18]uint16
	LogonTime               int64
	ConnectTime             int64
	DisconnectTime          int64
	LastInputTime           int64
	CurrentTime             int64
	IncomingBytes           uint32
	OutgoingBytes           uint32
	IncomingFrames          uint32
	OutgoingFrames          uint32
	IncomingCompressedBytes uint32
	OutgoingCompressedBytes uint32
}

// sessionInfo is a session's user and whether it is locked.
func sessionInfo(id uint32) (user, domain string, locked bool, err error) {
	var buf *wtsInfoEx
	var n uint32
	r1, _, e := procWTSQuerySessionInformationW.Call(0, uintptr(id), wtsSessionInfoEx,
		uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)))
	if err := callErr(r1, e); err != nil {
		return "", "", false, err
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(buf)))
	if n < uint32(unsafe.Sizeof(*buf)) || buf.Level != 1 {
		return "", "", false, fmt.Errorf("session %d: unexpected WTSINFOEX", id)
	}
	return windows.UTF16ToString(buf.UserName[:]), windows.UTF16ToString(buf.DomainName[:]),
		buf.SessionFlags == wtsSessionStateLock, nil
}

type userInfo1 struct {
	Name        *uint16
	Password    *uint16
	PasswordAge uint32
	Priv        uint32
	HomeDir     *uint16
	Comment     *uint16
	Flags       uint32
	ScriptPath  *uint16
}

type userInfo1003 struct {
	Password *uint16
}

// addUser makes a local account, or sets the password of one that is there.
func addUser(name, password, comment string) error {
	n, _ := windows.UTF16PtrFromString(name)
	p, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return err
	}
	c, _ := windows.UTF16PtrFromString(comment)
	ui := userInfo1{Name: n, Password: p, Priv: userPrivUser, Comment: c,
		Flags: ufScript | ufDontExpirePasswd | ufPasswdCantChange}
	r1, _, _ := procNetUserAdd.Call(0, 1, uintptr(unsafe.Pointer(&ui)), 0)
	switch r1 {
	case 0:
		return nil
	case nerrUserExists:
		info := userInfo1003{Password: p}
		r1, _, _ = procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(n)), 1003, uintptr(unsafe.Pointer(&info)), 0)
		if r1 != 0 {
			return fmt.Errorf("NetUserSetInfo %s: %w", name, windows.Errno(r1))
		}
		return nil
	}
	return fmt.Errorf("NetUserAdd %s: %w", name, windows.Errno(r1))
}

// deleteUser deletes a local account; one that is not there is no error.
func deleteUser(name string) error {
	n, _ := windows.UTF16PtrFromString(name)
	r1, _, _ := procNetUserDel.Call(0, uintptr(unsafe.Pointer(n)))
	if r1 != 0 && r1 != 2221 { // NERR_UserNotFound
		return fmt.Errorf("NetUserDel %s: %w", name, windows.Errno(r1))
	}
	return nil
}

// deleteProfile deletes an account's profile by its SID.
func deleteProfile(sid string) error {
	s, _ := windows.UTF16PtrFromString(sid)
	r1, _, e := procDeleteProfileW.Call(uintptr(unsafe.Pointer(s)), 0, 0)
	if err := callErr(r1, e); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return err
	}
	return nil
}

type lsaUnicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

type lsaObjectAttributes struct {
	Length                   uint32
	RootDirectory            windows.Handle
	ObjectName               *lsaUnicodeString
	Attributes               uint32
	SecurityDescriptor       uintptr
	SecurityQualityOfService uintptr
}

func lsaString(s string) lsaUnicodeString {
	u, _ := windows.UTF16FromString(s)
	n := uint16((len(u) - 1) * 2) //nolint:gosec // our own short names
	return lsaUnicodeString{Length: n, MaximumLength: n + 2, Buffer: &u[0]}
}

func lsaErr(status uintptr) error {
	if status == 0 {
		return nil
	}
	r1, _, _ := procLsaNtStatusToWinError.Call(status)
	return windows.Errno(r1)
}

// addRights gives an account rights, such as SeBatchLogonRight.
func addRights(sid *windows.SID, rights ...string) error {
	var attrs lsaObjectAttributes
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var policy windows.Handle
	st, _, _ := procLsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&attrs)), policyCreateAccount|policyLookupNames,
		uintptr(unsafe.Pointer(&policy)))
	if err := lsaErr(st); err != nil {
		return fmt.Errorf("LsaOpenPolicy: %w", err)
	}
	defer func() { _, _, _ = procLsaClose.Call(uintptr(policy)) }()
	list := make([]lsaUnicodeString, len(rights))
	for i, r := range rights {
		list[i] = lsaString(r)
	}
	st, _, _ = procLsaAddAccountRights.Call(uintptr(policy), uintptr(unsafe.Pointer(sid)),
		uintptr(unsafe.Pointer(&list[0])), uintptr(len(list)))
	if err := lsaErr(st); err != nil {
		return fmt.Errorf("LsaAddAccountRights: %w", err)
	}
	return nil
}

// removeRights takes every right from an account.
func removeRights(sid *windows.SID) error {
	var attrs lsaObjectAttributes
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var policy windows.Handle
	st, _, _ := procLsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&attrs)), policyCreateAccount|policyLookupNames,
		uintptr(unsafe.Pointer(&policy)))
	if err := lsaErr(st); err != nil {
		return fmt.Errorf("LsaOpenPolicy: %w", err)
	}
	defer func() { _, _, _ = procLsaClose.Call(uintptr(policy)) }()
	st, _, _ = procLsaRemoveAccountRights.Call(uintptr(policy), uintptr(unsafe.Pointer(sid)), 1, 0, 0)
	if err := lsaErr(st); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return fmt.Errorf("LsaRemoveAccountRights: %w", err)
	}
	return nil
}

// configureDistribution sets a distribution's flags and default user, for
// the account that runs this.
func configureDistribution(name string, uid uint32, flags uint32) error {
	n, _ := windows.UTF16PtrFromString(name)
	hr, _, _ := procWslConfigureDistribution.Call(uintptr(unsafe.Pointer(n)), uintptr(uid), uintptr(flags))
	if hr != 0 {
		return fmt.Errorf("WslConfigureDistribution: HRESULT %#x", hr)
	}
	return nil
}

// localGroups lists the local groups an account is in, directly or not.
func localGroups(account string) ([]string, error) {
	n, err := windows.UTF16PtrFromString(account)
	if err != nil {
		return nil, err
	}
	const lgIncludeIndirect, maxPreferredLength = 1, 0xFFFFFFFF
	var buf *byte
	var read, total uint32
	r1, _, _ := procNetUserGetLocalGroups.Call(0, uintptr(unsafe.Pointer(n)), 0, lgIncludeIndirect,
		uintptr(unsafe.Pointer(&buf)), maxPreferredLength, uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&total)))
	if r1 != 0 {
		return nil, windows.Errno(r1)
	}
	defer func() { _ = windows.NetApiBufferFree(buf) }()
	var out []string
	for _, name := range unsafe.Slice((**uint16)(unsafe.Pointer(buf)), read) {
		out = append(out, windows.UTF16PtrToString(name))
	}
	return out, nil
}
