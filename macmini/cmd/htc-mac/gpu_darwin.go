package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Metal -framework CoreGraphics -framework Foundation
#import <Metal/Metal.h>
#include <string.h>

typedef struct { char name[128]; uint64_t id, working_set; int family; } gpu_t;

// find_gpu fills in the GPU that the system offers, and reports whether there is one.
static int find_gpu(gpu_t *g) {
	@autoreleasepool {
		id<MTLDevice> d = MTLCreateSystemDefaultDevice();
		if (!d) d = MTLCopyAllDevices().firstObject;
		if (!d) return 0;
		strlcpy(g->name, d.name.UTF8String, sizeof g->name);
		g->id = d.registryID;
		g->working_set = d.recommendedMaxWorkingSetSize;
		for (int f = 1; f < 30; f++)
			if ([d supportsFamily:(MTLGPUFamily)(1000 + f)]) g->family = f;
		return 1;
	}
}
*/
import "C"

import (
	"fmt"
	"strings"
)

// describeGPU prints what condor_gpu_discovery would, if it knew Apple's GPUs.
func describeGPU(c *config) {
	var g C.gpu_t
	if !c.GPU || C.find_gpu(&g) == 0 {
		fmt.Println("DetectedGPUs = 0")
		return
	}
	name := strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' || r == '"' || r == '\\' {
			return -1
		}
		return r
	}, C.GoString(&g.name[0]))
	memory := int(uint64(g.working_set) >> 20)
	if c.MemoryMB > 0 {
		memory = min(memory, c.MemoryMB)
	}
	fmt.Printf("DetectedGPUs = \"GPU-apple0\"\nCommon = [ DeviceName = \"%s\"; GlobalMemoryMb = %d; MetalFamily = %d; UnifiedMemory = true ]\nGPU_apple0 = [ id = \"GPU-apple0\" ]\n",
		name, memory, int(g.family))
}
