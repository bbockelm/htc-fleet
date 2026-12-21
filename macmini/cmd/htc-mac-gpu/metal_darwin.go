package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Metal -framework IOKit -framework CoreFoundation -framework Foundation
#import <Metal/Metal.h>
#import <IOKit/IOKitLib.h>
#include <string.h>

typedef struct {
	char name[128], driver[64];
	uint64_t registry_id, working_set;
	int family, metal, cores, unified;
} gpu_t;

// accelerator is the IOAccelerator that Metal knows by this registry ID, or 0.
static io_service_t accelerator(uint64_t registry_id) {
	return IOServiceGetMatchingService(kIOMainPortDefault, IORegistryEntryIDMatching(registry_id));
}

static int64_t number_in(CFTypeRef v, int64_t otherwise) {
	int64_t n = otherwise;
	if (v && CFGetTypeID(v) == CFNumberGetTypeID()) CFNumberGetValue((CFNumberRef)v, kCFNumberSInt64Type, &n);
	return n;
}

static int64_t number_property(io_service_t s, CFStringRef key) {
	CFTypeRef v = IORegistryEntryCreateCFProperty(s, key, kCFAllocatorDefault, 0);
	int64_t n = number_in(v, 0);
	if (v) CFRelease(v);
	return n;
}

static void string_property(io_service_t s, CFStringRef key, char *out, size_t size) {
	CFTypeRef v = IORegistryEntryCreateCFProperty(s, key, kCFAllocatorDefault, 0);
	if (v && CFGetTypeID(v) == CFStringGetTypeID()) CFStringGetCString((CFStringRef)v, out, size, kCFStringEncodingUTF8);
	if (v) CFRelease(v);
}

// list_gpus fills in up to max GPUs, in Metal's order, and returns how many.
static int list_gpus(gpu_t *out, int max) {
	@autoreleasepool {
		int n = 0;
		for (id<MTLDevice> d in MTLCopyAllDevices()) {
			if (n == max) break;
			gpu_t *g = &out[n++];
			memset(g, 0, sizeof *g);
			if (d.name.UTF8String) strlcpy(g->name, d.name.UTF8String, sizeof g->name);
			g->registry_id = d.registryID;
			g->working_set = d.recommendedMaxWorkingSetSize;
			g->unified = d.hasUnifiedMemory;
			for (int f = 1; f < 30; f++)
				if ([d supportsFamily:(MTLGPUFamily)(MTLGPUFamilyApple1 + f - 1)]) g->family = f;
			// MTLGPUFamilyMetal3 is 5001, MTLGPUFamilyMetal4 5002.
			for (int f = 3; f < 12; f++)
				if ([d supportsFamily:(MTLGPUFamily)(5001 + f - 3)]) g->metal = f;
			io_service_t s = accelerator(g->registry_id);
			if (s) {
				g->cores = (int)number_property(s, CFSTR("gpu-core-count"));
				string_property(s, CFSTR("IOSourceVersion"), g->driver, sizeof g->driver);
				IOObjectRelease(s);
			}
		}
		return n;
	}
}

// gpu_sample reads the accelerator's PerformanceStatistics. It returns 0 on
// success, 1 without the accelerator and 2 without the statistics.
static int gpu_sample(uint64_t registry_id, int64_t *busy, int64_t *memory) {
	io_service_t s = accelerator(registry_id);
	if (!s) return 1;
	CFTypeRef stats = IORegistryEntryCreateCFProperty(s, CFSTR("PerformanceStatistics"), kCFAllocatorDefault, 0);
	IOObjectRelease(s);
	int rc = 2;
	if (stats && CFGetTypeID(stats) == CFDictionaryGetTypeID()) {
		CFDictionaryRef d = (CFDictionaryRef)stats;
		*busy = number_in(CFDictionaryGetValue(d, CFSTR("Device Utilization %")), -1);
		*memory = number_in(CFDictionaryGetValue(d, CFSTR("In use system memory")), -1);
		if (*busy >= 0 && *memory >= 0) rc = 0;
	}
	if (stats) CFRelease(stats);
	return rc;
}
*/
import "C"

import (
	"errors"
	"os"
	"time"
)

// gpus is every GPU that Metal offers.
func gpus() ([]device, error) {
	var buf [8]C.gpu_t
	n := int(C.list_gpus(&buf[0], C.int(len(buf))))
	if n == 0 {
		return nil, errors.New("no GPU in Metal's list")
	}
	out := make([]device, n)
	for i, g := range buf[:n] {
		out[i] = device{
			Name:         C.GoString(&g.name[0]),
			RegistryID:   uint64(g.registry_id),
			WorkingSetMB: int64(g.working_set >> 20),
			Unified:      g.unified != 0,
			Family:       int(g.family),
			Metal:        int(g.metal),
			Cores:        int(g.cores),
			Driver:       C.GoString(&g.driver[0]),
		}
	}
	return out, nil
}

// readGPU reads the IORegistry's statistics for the GPU, which every user may.
func readGPU(registryID uint64) (sample, error) {
	var busy, memory C.int64_t
	switch C.gpu_sample(C.uint64_t(registryID), &busy, &memory) {
	case 0:
		return sample{BusyPercent: float64(busy), MemoryBytes: int64(memory)}, nil
	case 1:
		return sample{}, errors.New("the GPU is not in the IORegistry")
	default:
		return sample{}, errNoStatistics
	}
}

// errNoStatistics is readGPU's answer for a GPU that keeps no statistics, such
// as the paravirtual GPU of a virtual Mac.
var errNoStatistics = errors.New("the GPU has no PerformanceStatistics")

func monitor(o *options, devices []device) error {
	t := time.NewTicker(sampleInterval)
	defer t.Stop()
	return watch(os.Stdout, o, devices, readGPU, t.C)
}
