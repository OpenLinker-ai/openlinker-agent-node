package sessionsandbox

import (
	"encoding/binary"
	"os"
	"slices"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/libsystem"
)

const (
	securityMagic      = 0x012cc16d
	securityOwnerBytes = 32
	securityBytes      = 4 + securityOwnerBytes + 4 + 4
	referenceBytes     = 8
	noAccessList       = 0xffffffff
	followNoLinks      = 0x800
)

func clearProtectionInside(directory *os.Root, name string) {
	opened, err := directory.Open(".")
	if err != nil {
		return
	}
	defer opened.Close()
	setAttribute(opened, name, unix.ATTR_CMN_FLAGS, encodeNumbers(0))
	setAttribute(opened, name, unix.ATTR_CMN_EXTENDED_SECURITY, slices.Concat(
		encodeNumbers(referenceBytes, securityBytes, securityMagic),
		make([]byte, securityOwnerBytes),
		encodeNumbers(noAccessList, 0),
	))
}

func setAttribute(directory *os.File, name string, attribute uint32, value []byte) {
	pointer, err := syscall.BytePtrFromString(name)
	setAttributes := libsystem.Symbol("setattrlistat")
	if err != nil || setAttributes == 0 {
		return
	}
	attributes := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: attribute}
	_, _, _ = libsystem.Call(setAttributes, directory.Fd(), uintptr(unsafe.Pointer(pointer)), uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(&value[0])), uintptr(len(value)), followNoLinks)
}

func encodeNumbers(values ...uint32) []byte {
	var encoded []byte
	for _, value := range values {
		encoded = binary.NativeEndian.AppendUint32(encoded, value)
	}
	return encoded
}
