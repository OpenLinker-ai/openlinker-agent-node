package servicehost

import (
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestRunEnvironmentKeepsOnlyTheBaseSetAndTheServiceFile(t *testing.T) {
	inherited := []string{
		"HOME=/home/pinned", "USER=me", "LOGNAME=me", "SHELL=/bin/zsh", "PATH=/usr/bin:/bin", "TMPDIR=/tmp/me",
		"LANG=en_US.UTF-8", "LC_ALL=C", "LC_CTYPE=UTF-8", "TZ=UTC",
		"XDG_CONFIG_HOME=/home/pinned/.config", "XDG_RUNTIME_DIR=/run/user/1000", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"ANTHROPIC_API_KEY=inherited-canary", "ANTHROPIC_AUTH_TOKEN=inherited-canary", "ANTHROPIC_BASE_URL=https://inherited.example",
		"CLAUDE_CONFIG_DIR=/inherited/claude", "CODEX_HOME=/inherited/codex", "CODEX_API_KEY=inherited-canary", "OPENAI_API_KEY=inherited-canary",
		"HTTP_PROXY=http://inherited:1", "HTTPS_PROXY=http://inherited:1", "ALL_PROXY=http://inherited:1", "NO_PROXY=inherited",
		"SSL_CERT_FILE=/inherited/ca.pem", "NODE_EXTRA_CA_CERTS=/inherited/ca.pem", "CODEX_CA_CERTIFICATE=/inherited/ca.pem",
		"OPENLINKER_AGENT_TOKEN=inherited-canary", "OPENLINKER_AGENT_NODE_CAPACITY=9", "SSH_AUTH_SOCK=/inherited/agent",
		"XDG_DATA_HOME=/inherited/data", "LD_PRELOAD=/inherited/lib.so", "malformed",
	}
	service, err := ParseEnvironment([]byte("OPENLINKER_AGENT_TOKEN=from-service-env\nANTHROPIC_API_KEY=from-service-env\nPATH=/opt/tools/bin\nHOME=/home/login\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := RunEnvironment(inherited, service)
	want := []string{
		"ANTHROPIC_API_KEY=from-service-env", "HOME=/home/login", "LANG=en_US.UTF-8", "LC_ALL=C", "LC_CTYPE=UTF-8", "LOGNAME=me",
		"OPENLINKER_AGENT_TOKEN=from-service-env", "PATH=/opt/tools/bin", "SHELL=/bin/zsh", "TMPDIR=/tmp/me", "TZ=UTC", "USER=me",
	}
	if runtime.GOOS == "linux" {
		want = append(want, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus", "XDG_CONFIG_HOME=/home/pinned/.config", "XDG_RUNTIME_DIR=/run/user/1000")
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("service environment:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, entry := range got {
		if strings.Contains(entry, "inherited") {
			t.Fatalf("an inherited value reached the service: %s", entry)
		}
	}
}

func TestBaseEnvironmentPinsTheValuesResolvedAtInstallTime(t *testing.T) {
	fixture := newTestHost(t)
	base := fixture.BaseEnvironment()
	if base["HOME"] != fixture.HomeDir || base["PATH"] != fixture.manager.DefaultPath() {
		t.Fatalf("base environment = %v", base)
	}
	if value, pinned := base["XDG_CONFIG_HOME"]; runtime.GOOS == "linux" && value != fixture.ConfigDir || runtime.GOOS != "linux" && pinned {
		t.Fatalf("configuration root pin = %q %v", value, pinned)
	}
	for name := range base {
		if !InheritedVariable(name) {
			t.Fatalf("the unit pins %s but the service would drop it", name)
		}
	}
}
