package sandbox

/*
#include <stdint.h>
#include <stdlib.h>
extern int sandbox_init_with_parameters(const char *profile, uint64_t flags, const char *const parameters[], char **errorbuf);
extern void sandbox_free_error(char *errorbuf);
*/
import "C"

import (
	"errors"
	"unsafe"
)

// Enter confines this process for good. Children inherit the sandbox and
// cannot leave it. On error the caller must not go on to run the job.
func (o Options) Enter() error {
	profile, params, err := o.Profile()
	if err != nil {
		return err
	}
	text := C.CString(profile)
	defer C.free(unsafe.Pointer(text))
	n := 2*len(params) + 1
	list := unsafe.Slice((**C.char)(C.calloc(C.size_t(n), C.size_t(unsafe.Sizeof(uintptr(0))))), n)
	i := 0
	for name, value := range params {
		list[i], list[i+1] = C.CString(name), C.CString(value)
		i += 2
	}
	var why *C.char
	if C.sandbox_init_with_parameters(text, 0, &list[0], &why) != 0 {
		defer C.sandbox_free_error(why)
		return errors.New("sandbox: " + C.GoString(why))
	}
	return nil
}
