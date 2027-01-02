package providertest

import (
	"testing"
)

func TestNextNativeEnrollmentParameters(t *testing.T) {
	value := NextHostConfig{Provider: "codex", Role: "session", ProviderURL: "http://127.0.0.1:42000"}
	if !offlineApproval("node", value) || !offlineApproval("plugin", value) {
		t.Fatal("local test enrollment missing")
	}
	for _, mutate := range []func(*NextHostConfig){
		func(h *NextHostConfig) { h.Token = "not-allowed" },
		func(h *NextHostConfig) { h.Node = "not-allowed" },
		func(h *NextHostConfig) { h.Provider = "other" },
		func(h *NextHostConfig) { h.Role = "parent" },
		func(h *NextHostConfig) { h.ProviderURL = "https://example.invalid" },
		func(h *NextHostConfig) { h.Agent = "not-allowed" },
		func(h *NextHostConfig) { h.Platform = "not-allowed" },
		func(h *NextHostConfig) { h.EvidenceDir = "/existing" },
		func(h *NextHostConfig) { h.Targets = []string{"x"} },
	} {
		copy := value
		mutate(&copy)
		if offlineApproval("node", copy) {
			t.Fatal("accepted runtime state during offline enrollment")
		}
	}
}
