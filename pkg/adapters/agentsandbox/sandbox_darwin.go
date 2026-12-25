package agentsandbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	launcherPath      = "/usr/bin/sandbox-exec"
	limiterShell      = "/bin/bash"
	fileLimitUnit     = 1024
	processesOfOthers = 32
	systemLocale      = "en_US.UTF-8"
)

var (
	readableSystem   = []string{"/Library/Apple/usr/libexec/oah", "/System/Volumes/Preboot/Cryptexes", "/private/etc/ssl", "/private/var/db/timezone", "/private/var/select"}
	readableDevice   = []string{"/dev/null", "/dev/zero", "/dev/random", "/dev/urandom"}
	systemAliases    = []string{"/tmp", "/var", "/etc"}
	allowedByDefault = []string{"process-info*", "file-map-executable", "nvram*", "iokit-get-properties", "iokit-open-service", "darwin-notification-post", "fs-quota*", "fs-snapshot*"}
	readableSysctl   = []string{
		"kern.argmax", "kern.hostname", "kern.maxfilesperproc", "kern.maxproc", "kern.osproductversion", "kern.osrelease", "kern.ostype",
		"kern.osvariant_status", "kern.osversion", "kern.secure_kernel", "kern.usrstack64", "kern.version", "sysctl.proc_cputype", "vm.loadavg",
	}
)

func Available(context.Context) error {
	if _, err := os.Stat(launcherPath); err != nil {
		return errors.New("the agent sandbox requires macOS sandbox-exec")
	}
	return nil
}

func ModelEndpoint(string) (string, int) { return "", 0 }

func (sandbox Sandbox) temporaryDirectory() string { return sandbox.Temp }

func ownTasks() (int, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	return len(processes), err
}

func taskAllowance(processes int) int { return processes + processes/2 + processesOfOthers }

func (sandbox Sandbox) launch(ctx context.Context, limits string, program []string) (*exec.Cmd, func() error, error) {
	if err := sandbox.writePolicy(); err != nil {
		return nil, nil, errors.New("the agent sandbox policy cannot be written")
	}
	arguments := append([]string{"-f", sandbox.PolicyPath, limiterShell, "-c", limits + `exec "$@"`, "openlinker-agent"}, program...)
	return exec.CommandContext(ctx, launcherPath, arguments...), func() error { return nil }, nil
}

func (sandbox Sandbox) writePolicy() error {
	policy, err := os.OpenFile(sandbox.PolicyPath, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = policy.WriteString(sandbox.profile())
	return errors.Join(err, policy.Close())
}

func quote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func filters(kind string, paths []string) string {
	rules := make([]string, 0, len(paths))
	for _, path := range paths {
		rules = append(rules, "("+kind+" "+quote(path)+")")
	}
	return strings.Join(rules, " ")
}

func (sandbox Sandbox) profile() string {
	own := []string{sandbox.Workspace, sandbox.Home, sandbox.Temp}
	trees := SystemDirectories()
	var files, links []string
	for _, path := range sandbox.ReadPaths {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			trees = append(trees, path)
		} else {
			files = append(files, path)
		}
	}
	for _, program := range sandbox.Programs {
		trees = append(trees, program.Trees...)
		files = append(files, program.Files...)
		links = append(links, slices.Collect(maps.Keys(program.Links))...)
	}
	visible := map[string]bool{}
	for _, path := range slices.Concat(own, trees, files, links, sandbox.Sockets, systemAliases) {
		for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
			visible[parent] = true
			if parent == filepath.Dir(parent) {
				break
			}
		}
	}
	executable := filters("subpath", slices.Concat(trees, own))
	if len(files) > 0 {
		executable += " " + filters("literal", files)
	}
	rules := []string{
		"(version 1)", "(deny default)", "(deny " + strings.Join(allowedByDefault, " ") + ")", "(allow process-fork)",
		"(allow process-exec* file-map-executable " + executable + ")",
		"(allow signal (target same-sandbox))",
		"(allow process-info* (target same-sandbox))",
		`(allow sysctl-read (sysctl-name-prefix "hw.") (sysctl-name-prefix "kern.proc.pgrp.") (sysctl-name-prefix "kern.proc.pid.") (sysctl-name-prefix "net.routetable.") ` + filters("sysctl-name", readableSysctl) + ")",
		`(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))`,
		"(allow file-read-metadata " + filters("literal", append(slices.Sorted(maps.Keys(visible)), systemAliases...)) + ")",
		`(allow file-read* (literal "/") ` + filters("subpath", trees) + " " + filters("literal", slices.Concat(readableDevice, files, links)) + ")",
		`(allow file-write-data (literal "/dev/null") (literal "/dev/zero"))`,
		"(allow file-read* file-write* " + filters("subpath", own) + ")",
		"(deny file-write-unlink " + filters("literal", own) + ")",
	}
	if sandbox.Model.Port > 0 {
		rules = append(rules, fmt.Sprintf(`(allow network-outbound (remote tcp4 "localhost:%d"))`, sandbox.Model.Port))
	}
	for _, socket := range sandbox.Sockets {
		rules = append(rules, "(allow network-outbound (remote unix-socket (path-literal "+quote(socket)+")))")
	}
	return strings.Join(rules, "\n") + "\n"
}
