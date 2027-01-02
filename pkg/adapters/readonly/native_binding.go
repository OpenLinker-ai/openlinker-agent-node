package readonly

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

type NativeConfig struct {
	Provider        string
	Version         string
	Executable      string
	Workspace       string
	Instructions    string `json:"-"`
	InstructionFile string
	Verify          func() error `json:"-"`
}

func nativeBuild(provider string) (string, string) {
	if runtime.GOARCH != "arm64" {
		return "", ""
	}
	switch runtime.GOOS + "/" + provider {
	case "darwin/codex":
		return "0.180.0", "80203a1d83c9e8ec14ae4089f33adc3cd0d9df1007498cb129f14b2fe811316c"
	case "darwin/claude":
		return "2.1.358", "82c0947e258f28cc8531d6d37fb367f06f2731c9bc06368a54038250c34b8d89"
	case "linux/codex":
		return "0.180.0", "d18547f82cd1c96d6610efd397cf313a64da3803bc2ee037fe20002ff65d624e"
	case "linux/claude":
		return "2.1.358", "8e28298e689f84b8fbe66f09ecf9acade601a50383a2bf4631bb33dd1c21c401"
	}
	return "", ""
}

func verifiedFile(name string, executable bool) (*os.File, error) {
	canonical, err := filepath.EvalSymlinks(name)
	if err != nil || !filepath.IsAbs(name) || canonical != name || filepath.Clean(name) != name || strings.ContainsAny(name, "\x00\n\r") {
		return nil, errConfig
	}
	st, err := os.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 {
		return nil, errConfig
	}
	if executable {
		if st.Mode().Perm()&0111 == 0 || st.Size() <= 0 || st.Size() > 512<<20 {
			return nil, errConfig
		}
	} else if !providersession.OwnedByCurrentUser(st) || st.Size() <= 0 || st.Size() > 32<<10 {
		return nil, errConfig
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, errConfig
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(st, current) || current.Mode() != st.Mode() {
		f.Close()
		return nil, errConfig
	}
	return f, nil
}

func NativeVersion(provider, executable string) (string, error) {
	version, expected := nativeBuild(provider)
	if version == "" {
		return "", errConfig
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return "", errConfig
	}
	f, err := verifiedFile(resolved, true)
	if err != nil {
		return "", errConfig
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, io.LimitReader(f, (512<<20)+1)); err != nil || hex.EncodeToString(h.Sum(nil)) != expected {
		return "", errConfig
	}
	return version, nil
}

func (n NativeConfig) current() bool {
	if n.Verify != nil && n.Verify() != nil {
		return false
	}
	name := "AGENTS.md"
	if n.Provider == "claude" {
		name = "CLAUDE.md"
	}
	if !filepath.IsAbs(n.Workspace) || filepath.Clean(n.Workspace) != n.Workspace || n.InstructionFile != filepath.Join(n.Workspace, name) ||
		!utf8.ValidString(n.Instructions) || strings.TrimSpace(n.Instructions) == "" || strings.ContainsRune(n.Instructions, 0) {
		return false
	}
	f, err := verifiedFile(n.InstructionFile, false)
	if err != nil {
		return false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (32<<10)+1))
	return err == nil && len(raw) <= 32<<10 && bytes.Equal(raw, []byte(n.Instructions))
}

func NativeBinding(cfg Config, channel string) (string, error) {
	n := cfg.Native
	if cfg.Validate() != nil || channel != "node_readonly_v1" && channel != "plugin_readonly_v1" || !n.current() {
		return "", errConfig
	}
	version, err := NativeVersion(n.Provider, n.Executable)
	if err != nil || version != n.Version {
		return "", errConfig
	}
	_, release := nativeBuild(n.Provider)
	h := sha256.New()
	for _, field := range []string{"native_isolation.v1", "explicit-instructions/1", channel, release, n.Provider, n.Version, cfg.Model, cfg.BaseURL, agentprompt.RuntimePrefix(n.Provider), n.Instructions} {
		fmt.Fprintf(h, "%d:", len(field))
		io.WriteString(h, field)
	}
	fmt.Fprintf(h, "/%t/%t/%t", cfg.Fresh, cfg.Files, cfg.Child)
	return "native_binding.v1." + hex.EncodeToString(h.Sum(nil)), nil
}

func (c *Client) NativeBinding() string {
	if c == nil {
		return ""
	}
	return c.binding
}
