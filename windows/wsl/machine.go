package wsl

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
)

// Machine is what the link writes to /run/htc-wsl/machine, for htc-zygote
// to report: what Windows knows of the PC.
type Machine struct {
	Manufacturer, Model, Serial, Hostname, WindowsBuild, ReportingKey string
}

// Report is the machine as the report that the link writes.
func (m Machine) Report() *Report {
	return NewReport(KindMachine).Set("Host", "wsl").Set("Manufacturer", m.Manufacturer).Set("Model", m.Model).
		Set("Serial", m.Serial).Set("Hostname", m.Hostname).Set("WindowsBuild", m.WindowsBuild).
		Set("ReportingKey", m.ReportingKey)
}

// ParseSMBIOS reads the manufacturer, model and serial number from the
// system information structure (type 1) of Windows' raw SMBIOS data, as
// GetSystemFirmwareTable returns it.
func ParseSMBIOS(raw []byte) (manufacturer, model, serial string, err error) {
	if len(raw) < 8 {
		return "", "", "", errors.New("SMBIOS data too short")
	}
	n := int(binary.LittleEndian.Uint32(raw[4:8]))
	table := raw[8:]
	if n < len(table) {
		table = table[:n]
	}
	for len(table) >= 4 {
		kind, length := table[0], int(table[1])
		if length < 4 || length > len(table) {
			break
		}
		end := bytes.Index(table[length:], []byte{0, 0})
		if end < 0 {
			break
		}
		strs := strings.Split(string(table[length:length+end]), "\x00")
		get := func(at int) string {
			if at >= length {
				return ""
			}
			i := int(table[at])
			if i == 0 || i > len(strs) {
				return ""
			}
			return strings.TrimSpace(strs[i-1])
		}
		if kind == 1 {
			return get(4), get(5), get(7), nil
		}
		if kind == 127 {
			break
		}
		table = table[length+end+2:]
	}
	return "", "", "", errors.New("no system information in the SMBIOS data")
}
