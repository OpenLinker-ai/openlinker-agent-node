package agentnode

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

func TestLocalHelperServerStopsDuringStart(t *testing.T) {
	for name, stop := range map[string]func(*LocalHelperServer, context.CancelFunc) error{
		"cancelled": func(_ *LocalHelperServer, cancel context.CancelFunc) error {
			cancel()
			return nil
		},
		"stopped": func(helper *LocalHelperServer, _ context.CancelFunc) error {
			return helper.Stop(context.Background())
		},
		"both": func(helper *LocalHelperServer, cancel context.CancelFunc) error {
			cancel()
			return helper.Stop(context.Background())
		},
	} {
		t.Run(name, func(t *testing.T) {
			var group sync.WaitGroup
			defer group.Wait()
			for range 100 {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				helper := &LocalHelperServer{}
				if err := helper.Start(ctx); err != nil {
					t.Fatal(err)
				}
				address := helper.listener.Addr().String()
				if err := stop(helper, cancel); err != nil {
					t.Fatal(err)
				}
				group.Go(func() {
					deadline := time.Now().Add(10 * time.Second)
					for {
						listener, err := net.Listen("tcp", address)
						if err == nil {
							_ = listener.Close()
							return
						}
						if time.Now().After(deadline) {
							t.Errorf("helper kept %s open: %v", address, err)
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				})
			}
		})
	}
}
