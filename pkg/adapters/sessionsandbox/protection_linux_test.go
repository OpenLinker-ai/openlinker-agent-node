package sessionsandbox

import (
	"encoding/binary"
	"math"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func denyNewFiles(t *testing.T, directory string) {
	t.Helper()
	const version, owner, group, others = 2, 0x01, 0x04, 0x20
	entry := func(tag uint16) []byte {
		return binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, uint32(tag)), math.MaxUint32)
	}
	list := slices.Concat(binary.LittleEndian.AppendUint32(nil, version), entry(owner), entry(group), entry(others))
	if err := unix.Setxattr(directory, "system.posix_acl_default", list, 0); err != nil {
		t.Fatal(err)
	}
}
