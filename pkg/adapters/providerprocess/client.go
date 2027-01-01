package providerprocess

import (
	"os"
	"os/exec"
	"sync"
)

var observeExit = awaitExit

type Client struct {
	command *exec.Cmd
	mu      sync.Mutex
	end     func() error
}

func Start(command *exec.Cmd) (*Client, error) {
	client := &Client{command: command, end: command.Cancel}
	if client.end == nil {
		client.end = client.endAlone
	} else {
		command.Cancel = client.Cancel
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return client, nil
}

func (client *Client) Cancel() error {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.end()
}

func (client *Client) Wait() error { return client.collect(false) }

func (client *Client) WaitAndEndGroup() error { return client.collect(true) }

func (client *Client) collect(endGroup bool) error {
	if client.command.ProcessState == nil {
		client.giveNumberBack(observeExit(client.command.Process), endGroup)
	}
	return client.command.Wait()
}

func (client *Client) giveNumberBack(exited, endGroup bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	if !exited {
		client.end = client.endAlone
		return
	}
	if endGroup {
		_ = client.end()
	}
	client.end = func() error { return os.ErrProcessDone }
}

func (client *Client) endAlone() error { return client.command.Process.Kill() }
