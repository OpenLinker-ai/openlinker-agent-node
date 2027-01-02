package providertest

import (
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/readonly"
)

func offlineApproval(host string, h NextHostConfig) bool {
	return (host == "node" || host == "plugin") && (h.Provider == "codex" || h.Provider == "claude") && (h.Role == "session" || h.Role == "child") &&
		fixtureEndpoint(h.ProviderURL) && reflect.DeepEqual(h, NextHostConfig{Provider: h.Provider, Role: h.Role, ProviderURL: h.ProviderURL})
}

func proveNativeHost(t *testing.T, host string, h NextHostConfig) {
	t.Helper()
	if !offlineApproval(host, h) {
		t.Fatal("invalid offline operator enrollment")
	}
	settings := map[string]string{}
	prepareNativeHost(t, &h, settings)
	file := settings["OPENLINKER_AGENT_INSTRUCTION_FILE"]
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal("operator instructions missing")
	}
	version := "0.180.0"
	if h.Provider == "claude" {
		version = "2.1.358"
	}
	cfg := readonly.Config{Fresh: h.Role == "session", Files: h.Role == "session", Child: h.Role == "child", BaseURL: h.ModelBase, Model: h.Model, Root: h.EvidenceDir,
		Native: readonly.NativeConfig{Provider: h.Provider, Version: version, Executable: h.Bin, Workspace: h.Workspace, Instructions: string(body), InstructionFile: file}}
	receipt, err := readonly.NativeBinding(cfg, host+"_readonly_v1")
	if err != nil {
		t.Fatal("operator identity was not verified")
	}
	fmt.Println("native_enrollment=" + receipt)
}
