package agentprompt

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

var errSource = errors.New("native Agent instruction source is unavailable or ambiguous")

const maxInstructionBytes = 32 << 10

type Source struct {
	provider, workspace, file, command, text string
	home, config                             string
	workspaceInfo, fileInfo, commandInfo     os.FileInfo
}

func OpenSource(provider, workspace, file, command string, env []string) (*Source, error) {
	s := &Source{provider: provider, workspace: workspace, file: file, command: command}
	name, homeName := "AGENTS.md", "CODEX_HOME"
	if provider == "claude" {
		name, homeName = "CLAUDE.md", "CLAUDE_CONFIG_DIR"
	} else if provider != "codex" {
		return nil, errSource
	}
	if runtime.GOOS == "windows" || !absolute(workspace) || !absolute(command) || file != filepath.Join(workspace, name) {
		return nil, errSource
	}
	if env == nil {
		env = os.Environ()
	}
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || v == "" {
			continue
		}
		switch strings.ToUpper(k) {
		case "HOME":
			if s.home != "" {
				return nil, errSource
			}
			s.home = v
		case homeName:
			if s.config != "" {
				return nil, errSource
			}
			s.config = v
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "CODEX_CA_CERTIFICATE", "OPENAI_BASE_URL", "ANTHROPIC_BASE_URL", "OPENLINKER_CODEX_RPC_LAUNCHER", "OPENLINKER_CODEX_RPC_PREPARE":
			return nil, errSource
		}
	}
	if !absolute(s.home) || s.config != "" && !absolute(s.config) {
		return nil, errSource
	}
	s.workspaceInfo, _ = os.Lstat(workspace)
	s.fileInfo, _ = os.Lstat(file)
	s.commandInfo, _ = os.Stat(command)
	text, err := s.read()
	if err != nil {
		return nil, err
	}
	s.text = text
	return s, nil
}

func absolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != filepath.Dir(path) && strings.TrimSpace(path) == path && !strings.ContainsAny(path, "\x00\r\n")
}

func (s *Source) Text() string { return s.text }

func (s *Source) File() string { return s.file }

func (s *Source) Verify() error {
	text, err := s.read()
	if err != nil || text != s.text {
		return errSource
	}
	return nil
}

func (s *Source) Codex(overrides map[string]json.RawMessage) {
	if s == nil {
		return
	}
	raw, _ := json.Marshal(s.text)
	overrides["developer_instructions"] = raw
	overrides["project_doc_max_bytes"] = json.RawMessage("0")
}

func (s *Source) Claude() []string {
	if s == nil {
		return nil
	}
	return []string{"--append-system-prompt-file", s.file}
}

func (s *Source) read() (string, error) {
	dir, err := os.Lstat(s.workspace)
	if err != nil || !dir.IsDir() || !os.SameFile(dir, s.workspaceInfo) || !private(dir) {
		return "", errSource
	}
	physical, err := filepath.EvalSymlinks(s.workspace)
	if err != nil || physical != s.workspace {
		return "", errSource
	}
	bin, err := os.Stat(s.command)
	if err != nil || !os.SameFile(bin, s.commandInfo) || !bin.Mode().IsRegular() || bin.Mode().Perm()&0111 == 0 || bin.Mode().Perm()&0022 != 0 || !bin.ModTime().Equal(s.commandInfo.ModTime()) || bin.Size() != s.commandInfo.Size() {
		return "", errSource
	}
	if !s.soleSource() {
		return "", errSource
	}
	info, err := os.Lstat(s.file)
	if err != nil || !os.SameFile(info, s.fileInfo) || !info.Mode().IsRegular() || !private(info) || info.Size() > maxInstructionBytes {
		return "", errSource
	}
	f, err := os.OpenInRoot(s.workspace, filepath.Base(s.file))
	if err != nil {
		return "", errSource
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(current, info) || !private(current) {
		return "", errSource
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxInstructionBytes+1))
	if err != nil || len(raw) > maxInstructionBytes || !utf8.Valid(raw) {
		return "", errSource
	}
	text := string(raw)
	if strings.TrimSpace(text) == "" || strings.ContainsAny(text, "\x00@") || strings.Contains(text, "!include") {
		return "", errSource
	}
	return text, nil
}

func private(info os.FileInfo) bool {
	return info.Mode().Perm()&0022 == 0 && providersession.OwnedByCurrentUser(info)
}

func absent(dir string, names ...string) bool {
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func (s *Source) soleSource() bool {
	if !absent(filepath.Join(s.home, ".agents"), "skills") {
		return false
	}
	project := []string{"AGENTS.override.md", ".codex", ".agents"}
	user := []string{"AGENTS.override.md", "AGENTS.md", "config.toml", "requirements.toml", "rules", "skills", "hooks.json"}
	folder := ".codex"
	if s.provider == "claude" {
		project = []string{"CLAUDE.local.md", ".claude"}
		user = []string{"CLAUDE.md", "CLAUDE.local.md", "settings.json", "settings.local.json", "rules", "skills", "agents", "plugins"}
		folder = ".claude"
		if !absent("/etc", "claude-code") || runtime.GOOS == "darwin" && !absent("/Library/Application Support", "ClaudeCode") {
			return false
		}
	} else if !absent("/etc", "codex") {
		return false
	}
	if !absent(filepath.Join(s.home, folder), user...) || s.config != "" && !absent(s.config, user...) {
		return false
	}
	for dir := s.workspace; ; dir = filepath.Dir(dir) {
		if !absent(dir, project...) || !absent(dir, ".mcp.json") || dir != s.workspace && !absent(dir, filepath.Base(s.file)) {
			return false
		}
		git, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			return git.IsDir()
		}
		if !os.IsNotExist(err) {
			return false
		}
		if dir == filepath.Dir(dir) {
			return true
		}
	}
}
