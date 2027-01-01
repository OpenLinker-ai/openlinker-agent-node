package providerprocess

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

const mountPointField = 4

var mountPointEscapes = strings.NewReplacer("\\", `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`)

type sandboxMembership struct {
	SandboxScope
	owner   string
	nesting int
}

func newSandboxMembership(scope SandboxScope) (*sandboxMembership, error) {
	if err := scope.unchanged(); err != nil {
		return nil, err
	}
	status, statusErr := readProcessFile("/proc/self/status")
	mounts, mountsErr := readProcessFile("/proc/self/mountinfo")
	owner, numbers := parseProcessStatus(status)
	switch {
	case statusErr != nil || mountsErr != nil || len(numbers) == 0 || numbers[0] != strconv.Itoa(os.Getpid()):
		return nil, fmt.Errorf("%w: /proc does not describe the processes that Node can see", ErrSandboxCheckUnavailable)
	case mountsPath(mounts, scope.Writable):
		return nil, fmt.Errorf("%w: the workspace of the session is a mount point outside of its sandbox as well", ErrSandboxCheckUnavailable)
	}
	return &sandboxMembership{SandboxScope: scope, owner: owner, nesting: len(numbers)}, nil
}

func (membership *sandboxMembership) owns(process runningProcess) (bool, error) {
	member, _, err := membership.inspect(process)
	return member, err
}

func (membership *sandboxMembership) recognizes(process runningProcess) (bool, error) {
	member, first, err := membership.inspect(process)
	return member && first, err
}

func (membership *sandboxMembership) inspect(process runningProcess) (member, first bool, err error) {
	status, err := readProcessFile(processDirectory(process.pid) + "/status")
	if err != nil {
		return false, false, unlessHidden(err)
	}
	owner, numbers := parseProcessStatus(status)
	if owner != membership.owner || len(numbers) <= membership.nesting {
		return false, false, nil
	}
	mounts, err := inspectProcess(process.pid, func(directory string) ([]byte, error) { return readProcessFile(directory + "/mountinfo") })
	if err != nil {
		return false, false, unlessHidden(err)
	}
	if !mountsPath(mounts, membership.Writable) {
		return false, false, nil
	}
	return true, numbers[membership.nesting] == "1", membership.unchanged()
}

func unlessHidden(err error) error {
	if processEnded(err) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

func parseProcessStatus(status []byte) (owner string, numbers []string) {
	for line := range strings.Lines(string(status)) {
		name, value, _ := strings.Cut(line, ":")
		fields := strings.Fields(value)
		switch {
		case name == "Uid" && len(fields) > 0:
			owner = fields[0]
		case name == "NSpid":
			numbers = fields
		}
	}
	return owner, numbers
}

func mountsPath(mounts []byte, path string) bool {
	point := []byte(mountPointEscapes.Replace(path))
	for line := range bytes.Lines(mounts) {
		if fields := bytes.Fields(line); len(fields) > mountPointField && bytes.Equal(fields[mountPointField], point) {
			return true
		}
	}
	return false
}
