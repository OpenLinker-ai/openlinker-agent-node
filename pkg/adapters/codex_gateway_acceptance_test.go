//go:build darwin || linux

package adapters

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func privateAuthority(t *testing.T, host string) (tls.Certificate, string) {
	t.Helper()
	issue := func(template, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if parent == nil {
			parent, signer = template, key
		}
		raw, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := x509.ParseCertificate(raw)
		if err != nil {
			t.Fatal(err)
		}
		return certificate, key
	}
	valid := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "OpenLinker acceptance"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), BasicConstraintsValid: true}
	root := valid
	root.IsCA, root.KeyUsage = true, x509.KeyUsageCertSign
	authority, authorityKey := issue(&root, nil, nil)
	leaf := valid
	leaf.SerialNumber, leaf.DNSNames = big.NewInt(2), []string{host}
	leaf.KeyUsage, leaf.ExtKeyUsage = x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	server, serverKey := issue(&leaf, authority, authorityKey)
	path := filepath.Join(t.TempDir(), "authority.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{server.Raw}, PrivateKey: serverKey}, path
}

func tunnelTo(t *testing.T, address string) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "gateway.example:443" {
			http.Error(w, "only the gateway is reachable", http.StatusForbidden)
			return
		}
		upstream, err := net.Dial("tcp", address)
		if err != nil {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}

func TestInstalledCodexUsesTheGatewayKeyWithoutRevealingIt(t *testing.T) {
	key := syntheticSecret("gateway-key")
	config := installedClientConfig(t, "codex")
	certificate, authority := privateAuthority(t, "gateway.example")
	var mu sync.Mutex
	var bodies, wrong []string
	gateway := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[]}`)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, string(body))
		if r.Header.Get("Authorization") != "Bearer "+key || r.URL.Path != "/vendor/v1/responses" {
			wrong = append(wrong, r.URL.Path)
		}
		identity := fmt.Sprintf("scan_%d", len(bodies))
		item := map[string]any{"id": identity, "type": "function_call", "call_id": identity, "name": "exec_command", "arguments": jsonObject(map[string]any{"cmd": "/bin/bash ./scan.sh", "yield_time_ms": 10000, "max_output_tokens": 2000})}
		if len(bodies)%2 == 0 {
			item = map[string]any{"id": "answer", "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "scan complete", "annotations": []any{}}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": identity}},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": map[string]any{"id": identity, "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30}}},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], jsonObject(event))
		}
	}))
	gateway.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	gateway.StartTLS()
	defer gateway.Close()
	home := environmentValue(config.Env, "HOME")
	config.CodexBaseURL, config.Model = "https://gateway.example/vendor/v1", "gpt-5.4"
	config.Env = replaceEnvironment(config.Env, map[string]string{"CODEX_API_KEY": key, "HTTPS_PROXY": tunnelTo(t, gateway.Listener.Addr().String()), "CODEX_CA_CERTIFICATE": authority})
	prepared, closeSession, err := prepareIsolatedSession(context.Background(), config, isolationRun("gateway"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"scan.sh": programScan(), "key-pattern": key[len("synthetic-"):] + "\n"} {
		if err := os.WriteFile(filepath.Join(prepared.Workspace, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := closeSession(); err != nil {
		t.Fatal(err)
	}
	provider, err := NewProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	for turn := range 2 {
		result, err := provider.Run(context.Background(), isolationRun("gateway"))
		if err != nil || result.Error != nil {
			t.Fatalf("turn %d: %v %+v", turn, err, result.Error)
		}
		if output := result.Output.(map[string]any); output["summary"] != "scan complete" || output["codex_session_resumed"] != (turn == 1) {
			t.Fatalf("turn %d: %v", turn, output)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 || len(wrong) != 0 {
		t.Fatalf("%d gateway requests, without the key: %v", len(bodies), wrong)
	}
	for _, body := range []string{bodies[1], bodies[3]} {
		reports := programScanReport.FindAllStringSubmatch(body, -1)
		if len(reports) == 0 {
			t.Fatalf("the command did not report its scan: %s", body[max(0, len(body)-1500):])
		}
		for _, report := range reports {
			if report[1] == "0" || report[2] != "0" {
				t.Fatalf("a command inspected %s programs and found the key in %s of them", report[1], report[2])
			}
		}
	}
	for _, root := range []string{home, config.SessionIsolation.Root, config.SessionIsolation.TempRoot} {
		if root == "" {
			continue
		}
		if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return nil
			}
			if raw, err := os.ReadFile(path); err == nil && bytes.Contains(raw, []byte(key)) {
				t.Errorf("the key was stored in %s", path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
