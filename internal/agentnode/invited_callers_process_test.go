package agentnode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestCompiledInvitedCallers(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires POSIX command and interrupt support")
	}
	binary := filepath.Join(t.TempDir(), "openlinker-agent-node")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", binary, "../../cmd/openlinker-agent-node")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	backend := testJSONServer(t, func(request testRequest) (int, any) {
		var body map[string]any
		if json.Unmarshal(request.Body, &body) != nil || request.Header.Get("Authorization") != "" {
			return http.StatusBadRequest, nil
		}
		if request.Path == "/rpc" {
			if body["method"] != "SendMessage" {
				return http.StatusBadRequest, nil
			}
			return http.StatusOK, JSONMap{"jsonrpc": "2.0", "id": body["id"], "result": body["params"]}
		}
		return http.StatusOK, JSONMap{"output": body}
	})
	defer backend.Close()

	for _, mode := range []string{"http", "openclaw", "command", "a2a"} {
		t.Run(mode, func(t *testing.T) {
			baseline := runInvitedCallerBridge(t, ctx, binary, mode, backend.URL, false)
			enabled := runInvitedCallerBridge(t, ctx, binary, mode, backend.URL, true)
			if !reflect.DeepEqual(enabled, baseline) {
				t.Fatalf("enabling the feature changed the delivered task: %v vs %v", enabled, baseline)
			}
		})
	}
}

func runInvitedCallerBridge(t *testing.T, ctx context.Context, binary, mode, backendURL string, enabled bool) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	t.Logf("accept invited callers = %t", enabled)
	core := &shutdownTestCore{queue: []shutdownTestRun{shutdownTestRunA}}
	rejected := make(chan openlinker.RuntimeHelloPayload, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == shutdownTestRuntimePath+"/sessions" && core.snapshot().sessionAttempts > 0 {
			var hello openlinker.RuntimeHelloPayload
			if !core.decode(w, r, &hello) {
				return
			}
			select {
			case rejected <- hello:
			default:
			}
			writeJSON(w, http.StatusUpgradeRequired, JSONMap{"error": JSONMap{"code": "RUNTIME_CLIENT_UPGRADE_REQUIRED", "message": "Runtime client upgrade required"}})
			return
		}
		core.ServeHTTP(w, r)
	}))
	defer server.Close()
	home := t.TempDir()
	start := func(accept bool) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary)
		cmd.Dir = home
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir(),
			"OPENLINKER_URL=" + server.URL, "OPENLINKER_AGENT_ID=" + shutdownTestAgentID,
			"OPENLINKER_AGENT_TOKEN=synthetic-caller-test-token",
			"OPENLINKER_AGENT_NODE_DATA_DIR=" + filepath.Join(home, "state"),
			"OPENLINKER_AGENT_NODE_TRANSPORT=pull", "OPENLINKER_AGENT_NODE_HELPER=false",
			"OPENLINKER_AGENT_NODE_ADAPTER=" + mode, "OPENLINKER_AGENT_NODE_HTTP_URL=" + backendURL,
			"OPENLINKER_AGENT_NODE_COMMAND=/bin/cat", "OPENLINKER_AGENT_NODE_A2A_BASE_URL=" + backendURL + "/rpc",
		}
		if accept {
			cmd.Env = append(cmd.Env, invitedCallerSwitch+"=yes")
		}
		return cmd
	}
	cmd := start(enabled)
	log := &shutdownTestLog{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	eventuallyForTest(t, 10*time.Second, func() bool { return len(core.snapshot().results) != 0 }, "SDK result")
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("shutdown: %v %s", err, log.String())
	}
	state := core.snapshot()
	want := openlinker.RuntimeRequiredFeatures()
	if enabled {
		want = append(want, invitedCallerFeature)
	}
	if !slices.Equal(state.hello.Features, want) || state.hello.ContractDigest != openlinker.RuntimeContractDigest {
		t.Fatalf("unexpected handshake features: %v", state.hello.Features)
	}
	if len(state.unexpected) != 0 || len(state.claimed) != 1 || len(state.results) != 1 || state.results[0].Status != "success" {
		t.Fatalf("unexpected Runtime calls: %v, claims=%d results=%+v", state.unexpected, len(state.claimed), state.results)
	}
	output := state.results[0].Output
	if mode == "a2a" {
		params := jsonMapFromAny(output["a2a"])
		expected := map[string]any{"openlinker_run_id": shutdownTestRunA.RunID, "openlinker_source": "agent_runtime"}
		if !reflect.DeepEqual(params["metadata"], expected) || params["message"] == nil {
			t.Fatalf("unexpected A2A projection: %v", output)
		}
	} else {
		expected := map[string]any{"input": map[string]any{"text": "shutdown test"}, "run_id": shutdownTestRunA.RunID,
			"metadata": map[string]any{"source": "shutdown-test"}, "a2a": nil}
		if !reflect.DeepEqual(output, expected) {
			t.Fatalf("unexpected backend envelope: %v", output)
		}
	}
	if mode != "http" {
		return output
	}
	restart := start(!enabled)
	raw, err := restart.CombinedOutput()
	if err == nil || !strings.Contains(string(raw), "RUNTIME_CLIENT_UPGRADE_REQUIRED") || len(rejected) != 1 {
		t.Fatalf("changed features were not rejected on restart: %v %s", err, raw)
	}
	hello := <-rejected
	if hello.NodeID != state.hello.NodeID || hello.WorkerID != state.hello.WorkerID || hello.NodeVersion != state.hello.NodeVersion ||
		hello.SessionEpoch <= state.hello.SessionEpoch || slices.Contains(hello.Features, invitedCallerFeature) == enabled || len(core.snapshot().claimed) != 1 {
		t.Fatal("restart changed identity, ignored the new setting or ran after rejection")
	}
	return output
}
