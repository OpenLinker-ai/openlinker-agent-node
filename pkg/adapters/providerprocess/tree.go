//go:build darwin || linux

package providerprocess

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"
)

const (
	treeSearchLimit = time.Second
	treeSearchPause = 10 * time.Millisecond
	treeQuietScans  = 2
)

var sendSignal = syscall.Kill

type processTree struct {
	list   func() ([]runningProcess, error)
	find   func(int) (runningProcess, error)
	signal func(int, syscall.Signal) error
	limit  time.Duration
	pause  time.Duration
}

func systemTree() processTree {
	return processTree{list: runningProcesses, find: findProcess, signal: sendSignal, limit: treeSearchLimit, pause: treeSearchPause}
}

func ConfigureTree(command *exec.Cmd) {
	Configure(command)
	endGroup := command.Cancel
	command.Cancel = func() error {
		if command.Process != nil {
			tree := systemTree()
			if client, err := tree.find(command.Process.Pid); err == nil && client.parent == os.Getpid() {
				tree.endDescendants(client)
			}
		}
		return endGroup()
	}
}

func (tree processTree) endDescendants(root runningProcess) {
	if !tree.send(root, syscall.SIGSTOP) {
		return
	}
	stopped, known := []runningProcess{}, map[processKey]bool{root.key(): true}
	deadline := time.Now().Add(tree.limit)
	for quiet := 0; quiet < treeQuietScans && time.Now().Before(deadline); time.Sleep(tree.pause) {
		processes, err := tree.list()
		if err != nil {
			break
		}
		quiet++
		for _, process := range descendants(processes, known) {
			if tree.send(process, syscall.SIGSTOP) {
				stopped, quiet = append(stopped, process), 0
				known[process.key()] = true
			}
		}
	}
	for _, process := range slices.Backward(stopped) {
		tree.send(process, syscall.SIGKILL)
	}
	for deadline := time.Now().Add(tree.limit); slices.ContainsFunc(stopped, tree.remains) && time.Now().Before(deadline); {
		time.Sleep(tree.pause)
	}
}

func descendants(processes []runningProcess, known map[processKey]bool) []runningProcess {
	children, parents := map[int][]runningProcess{}, []runningProcess{}
	for _, process := range processes {
		children[process.parent] = append(children[process.parent], process)
		if known[process.key()] {
			parents = append(parents, process)
		}
	}
	found := []runningProcess{}
	for index := 0; index < len(parents); index++ {
		for _, child := range children[parents[index].pid] {
			if !known[child.key()] {
				found = append(found, child)
				parents = append(parents, child)
			}
		}
	}
	return found
}

func (tree processTree) send(process runningProcess, signal syscall.Signal) bool {
	current, err := tree.find(process.pid)
	return err == nil && current.key() == process.key() && tree.signal(process.pid, signal) == nil
}

func (tree processTree) end(process runningProcess) (bool, error) {
	if ended, err := tree.ended(process); ended || err != nil {
		return false, err
	}
	tree.endDescendants(process)
	for deadline := time.Now().Add(tree.limit); ; time.Sleep(tree.pause) {
		if ended, err := tree.ended(process); ended || err != nil {
			return true, err
		}
		if time.Now().After(deadline) {
			return true, ErrSandboxCleanup
		}
		_ = tree.signal(-process.pid, syscall.SIGKILL)
		tree.send(process, syscall.SIGKILL)
	}
}

func (tree processTree) remains(process runningProcess) bool {
	ended, _ := tree.ended(process)
	return !ended
}

func (tree processTree) ended(process runningProcess) (bool, error) {
	current, err := tree.find(process.pid)
	if processEnded(err) || err == nil && current.key() != process.key() {
		return true, nil
	}
	if err != nil {
		return false, errors.Join(ErrSandboxCleanup, err)
	}
	return false, nil
}
