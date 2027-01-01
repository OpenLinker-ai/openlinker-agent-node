//go:build !darwin && !linux

package providerprocess

import "os/exec"

func ConfigureTree(command *exec.Cmd) { Configure(command) }
