package acp

/*
#cgo CFLAGS: -D_GNU_SOURCE
#include "acp.h"
#include <stdlib.h>
*/
import "C"

import (
	"os"
	"unsafe"
)

// WorkerArg marks the inherited session lock close-on-exec for any tools.
func WorkerArg(arg string) (bool, error) {
	raw := C.CString(arg)
	defer C.free(unsafe.Pointer(raw))
	if status := int(C.acp_worker_arg(raw)); status != 0 {
		if status < 0 {
			return false, os.ErrInvalid
		}
		return true, nil
	}
	return false, nil
}

func Run(args []string, model, home string, authMissing bool) int {
	exe, err := os.Executable()
	if err != nil {
		return 1
	}
	executable, modelID, storage, name := C.CString(exe), C.CString(model), C.CString(home), C.CString("goagent")
	defer C.free(unsafe.Pointer(executable))
	defer C.free(unsafe.Pointer(modelID))
	defer C.free(unsafe.Pointer(storage))
	defer C.free(unsafe.Pointer(name))

	flags := make([]*C.char, len(args))
	for i, arg := range args {
		flags[i] = C.CString(arg)
		defer C.free(unsafe.Pointer(flags[i]))
	}
	missing := C.int(0)
	if authMissing {
		missing = 1
	}
	return int(C.acp_run(executable, unsafe.SliceData(flags), C.size_t(len(flags)), modelID, storage, name, missing))
}
