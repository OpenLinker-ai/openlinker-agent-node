package servicehost

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unicode/utf8"
)

const maximumEnvironmentBytes = 1 << 20

type Environment struct {
	keys   []string
	values map[string]string
}

func (environment Environment) Lookup(key string) (string, bool) {
	value, ok := environment.values[key]
	return value, ok
}

func (environment Environment) Keys() []string {
	return append([]string(nil), environment.keys...)
}

func ParseEnvironment(raw []byte) (Environment, error) {
	if len(raw) > maximumEnvironmentBytes {
		return Environment{}, errors.New("the environment file is larger than 1 MiB")
	}
	environment := Environment{values: map[string]string{}}
	for index, line := range strings.Split(string(raw), "\n") {
		number := index + 1
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !utf8.ValidString(line) || containsControlCharacter(line) {
			return Environment{}, fmt.Errorf("line %d: contains invalid or control characters", number)
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			return Environment{}, fmt.Errorf("line %d: expected NAME=value", number)
		}
		if !validVariableName(key) {
			return Environment{}, fmt.Errorf("line %d: invalid variable name; write NAME=value without export, quotes or spaces around the name", number)
		}
		if _, duplicate := environment.values[key]; duplicate {
			return Environment{}, fmt.Errorf("line %d: %s is set more than once", number, key)
		}
		if quoted(value) {
			return Environment{}, fmt.Errorf("line %d: %s: values are used literally; remove the surrounding quotes", number, key)
		}
		environment.keys = append(environment.keys, key)
		environment.values[key] = value
	}
	return environment, nil
}

func containsControlCharacter(line string) bool {
	for _, character := range line {
		if character == '\t' {
			continue
		}
		if character < 0x20 || character == 0x7f {
			return true
		}
	}
	return false
}

func validVariableName(name string) bool {
	if name == "" {
		return false
	}
	for index := 0; index < len(name); index++ {
		character := name[index]
		letter := character >= 'A' && character <= 'Z' || character >= 'a' && character <= 'z' || character == '_'
		if !letter && (index == 0 || character < '0' || character > '9') {
			return false
		}
	}
	return true
}

func quoted(value string) bool {
	if len(value) < 2 {
		return false
	}
	first, last := value[0], value[len(value)-1]
	return first == last && (first == '"' || first == '\'')
}

var inheritedVariables = map[string]bool{
	"HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "PATH": true, "TMPDIR": true, "LANG": true, "TZ": true,
}

var inheritedLinuxVariables = map[string]bool{
	"XDG_CONFIG_HOME": true, "XDG_RUNTIME_DIR": true, "DBUS_SESSION_BUS_ADDRESS": true,
}

func InheritedVariable(name string) bool {
	if inheritedVariables[name] || strings.HasPrefix(name, "LC_") {
		return true
	}
	return runtime.GOOS == "linux" && inheritedLinuxVariables[name]
}

func RunEnvironment(inherited []string, service Environment) []string {
	values := map[string]string{}
	var order []string
	set := func(name, value string) {
		if _, known := values[name]; !known {
			order = append(order, name)
		}
		values[name] = value
	}
	for _, entry := range inherited {
		name, value, found := strings.Cut(entry, "=")
		if found && InheritedVariable(name) {
			set(name, value)
		}
	}
	for _, name := range service.keys {
		set(name, service.values[name])
	}
	result := make([]string, 0, len(order))
	for _, name := range order {
		result = append(result, name+"="+values[name])
	}
	return result
}
