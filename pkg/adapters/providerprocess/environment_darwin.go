package providerprocess

import (
	"errors"
	"slices"
	"strings"
	"unsafe"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/internal/libsystem"
)

var harmlessVariables = []string{
	"COMMAND_MODE", "HOME", "LANG", "LOGNAME", "PATH", "PWD", "SHELL", "SHLVL", "TERM", "TMPDIR", "TZ", "USER",
	"XPC_FLAGS", "XPC_SERVICE_NAME", "__CFBundleIdentifier", "__CF_USER_TEXT_ENCODING",
}

func HideEnvironment() error {
	locate := libsystem.Symbol("_NSGetEnviron")
	if locate == 0 {
		return errors.New("this system does not reveal where the environment of a program is kept")
	}
	address, _, _ := libsystem.Call(locate, 0, 0, 0, 0, 0, 0)
	environment := *(**[1 << 20]*byte)(unsafe.Pointer(&address))
	if environment == nil {
		return errors.New("the environment of this program cannot be located")
	}
	entries := *(**[1 << 20]*byte)(unsafe.Pointer(environment))
	if entries == nil {
		return nil
	}
	for _, entry := range entries {
		if entry == nil {
			return nil
		}
		length := 0
		for *(*byte)(unsafe.Add(unsafe.Pointer(entry), length)) != 0 {
			length++
		}
		text := unsafe.Slice(entry, length)
		if name, _, found := strings.Cut(string(text), "="); !found || !harmlessVariable(name) {
			clear(text)
		}
	}
	return errors.New("the environment of this program has too many entries")
}

func harmlessVariable(name string) bool {
	return strings.HasPrefix(name, "LC_") || slices.Contains(harmlessVariables, name)
}
