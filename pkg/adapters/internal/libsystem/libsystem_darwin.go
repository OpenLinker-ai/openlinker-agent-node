package libsystem

import (
	"syscall"
	"unsafe"
)

//go:cgo_import_dynamic libc_dlsym dlsym "/usr/lib/libSystem.B.dylib"

var libc_dlsym_trampoline_addr uintptr

const defaultSearch = ^uintptr(1)

//go:linkname Call syscall.syscall6
func Call(function, a1, a2, a3, a4, a5, a6 uintptr) (first, second uintptr, err syscall.Errno)

func Symbol(name string) uintptr {
	pointer, err := syscall.BytePtrFromString(name)
	if err != nil {
		return 0
	}
	address, _, _ := Call(libc_dlsym_trampoline_addr, defaultSearch, uintptr(unsafe.Pointer(pointer)), 0, 0, 0, 0)
	return address
}
