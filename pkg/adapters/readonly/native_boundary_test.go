package readonly

import (
	"testing"
)

func TestNextNativeCannotStartDedicatedModel(t *testing.T) {
	for _, channel := range []string{"node_readonly_v1", "plugin_readonly_v1"} {
		t.Run(channel, func(t *testing.T) {
			server, cfg := nextModel(t)
			conn, err := Open(t.Context(), cfg, channel)
			if conn != nil || err == nil || server.preflight != 0 || len(server.calls()) != 0 {
				t.Fatal("an unproven protected provider used the standalone model")
			}
		})
	}
}
