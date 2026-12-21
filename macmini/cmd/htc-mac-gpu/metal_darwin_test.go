//go:build cgo

package main

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// The GPU of the Mac that runs the test, as the startd would see it.
func TestThisMac(t *testing.T) {
	devices, err := gpus()
	if err != nil {
		t.Skip(err)
	}
	for _, d := range devices {
		if d.Name == "" || d.WorkingSetMB <= 0 || d.Family <= 0 || d.RegistryID == 0 {
			t.Errorf("%+v", d)
		}
		s, err := readGPU(d.RegistryID)
		if errors.Is(err, errNoStatistics) {
			t.Logf("%s: %v", d.Name, err)
		} else if err != nil {
			t.Errorf("%s: %v", d.Name, err)
		} else if s.BusyPercent < 0 || s.BusyPercent > 100 || s.MemoryBytes < 0 {
			t.Errorf("%s: %+v", d.Name, s)
		}
	}
	var out, errs bytes.Buffer
	if rc := run([]string{"-properties", "-extra"}, &out, &errs, gpus, monitor); rc != 0 || errs.Len() > 0 {
		t.Fatalf("%d: %s", rc, errs.String())
	}
	t.Log("\n" + out.String())
	ad, err := classad.ParseOld(out.String())
	if err != nil {
		t.Fatal(err)
	}
	ids, _ := ad.EvaluateAttrString("DetectedGPUs")
	if !strings.HasPrefix(ids, "GPU-apple0") {
		t.Errorf("DetectedGPUs %q", ids)
	}
	if len(devices) == 1 {
		name, memory := eval(t, ad, "Common.DeviceName"), eval(t, ad, "Common.GlobalMemoryMb")
		if name != `"`+sanitize(devices[0].Name)+`"` || memory != strconv.FormatInt(devices[0].WorkingSetMB, 10) {
			t.Errorf("DeviceName %v, GlobalMemoryMb %v", name, memory)
		}
	}
}
