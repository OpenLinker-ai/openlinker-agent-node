package sessionsandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type Session struct {
	config Config
	ownedSession
	data, policy, runtimeBin string
	temporary                openedDirectory
}

const runnerName = "runner.mjs"

//go:embed runner.mjs
var runnerSource []byte

func Scope(parts ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("openlinker/native-session/v1"))
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "/%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Open launches storage for the historical whole-client SRT boundary.
//
// Deprecated: retained for experimental API compatibility and regression only.
// Node native mode uses OpenClient plus the official client's tool sandbox.
func Open(ctx context.Context, c Config, scope string) (_ *Session, err error) {
	return openSession(ctx, c, scope, true)
}

// OpenClient allocates locked, private session storage for a trusted host client.
// It does not sandbox that client or change its authentication home. The caller
// must enforce a tool sandbox before executing any model-controlled operation.
func OpenClient(ctx context.Context, c Config, scope string) (*Session, error) {
	return openSession(ctx, c, Scope("host-client-v1", scope), false)
}

func openSession(ctx context.Context, c Config, scope string, outer bool) (_ *Session, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !c.Enabled() || scope == "" {
		return nil, errors.New("native sandbox and trusted scope are required")
	}
	var bin string
	if outer {
		bin, err = resolveRuntime(c.RuntimeBin)
		if err != nil {
			return nil, err
		}
	}
	root, err := privateRoot(c.Root)
	if err != nil {
		return nil, err
	}
	c.Root = root
	tempRoot := "/tmp"
	if c.TempRoot != "" {
		tempRoot, err = privateRoot(c.TempRoot)
		if err != nil {
			return nil, fmt.Errorf("invalid SESSION_TEMP_ROOT: %w", err)
		}
		// Reserve room for olns-<random>/t/claude-socks-<random>.sock under
		// the platform's short AF_UNIX path limit. Count bytes, not runes.
		if len(tempRoot) > 40 {
			return nil, errors.New("resolved SESSION_TEMP_ROOT must be at most 40 bytes for sandbox sockets")
		}
		c.TempRoot = tempRoot
	}
	owned, err := lockSession(ctx, root, Scope(c.Namespace, scope))
	if err != nil {
		return nil, err
	}
	policy := "policy-" + rand.Text() + ".json"
	defer func() {
		if err != nil {
			_ = owned.directory.Remove(policy)
			_ = owned.release()
		}
	}()
	if err := owned.recordUse(c); err != nil {
		return nil, err
	}
	if err := owned.prepareDirectories(); err != nil {
		return nil, owned.settled(err)
	}
	if !outer {
		if _, err := owned.stopProcesses(); err != nil {
			return nil, err
		}
	}
	// Each invocation gets an immutable policy outside the client's readable
	// tree. A different session cannot change it through an allowed workspace.
	if err := owned.create(policy); err != nil {
		return nil, owned.failed("cannot prepare sandbox policy")
	}
	if outer {
		if err := owned.write(runnerName, runnerSource); err != nil {
			return nil, owned.failed("cannot prepare native sandbox runner")
		}
	}
	// AF_UNIX socket paths are limited to about 100 bytes. Persistent roots
	// can be much longer, so each invocation gets a short, private temp root.
	temporary, err := newTemporaryDirectory(tempRoot)
	if err != nil {
		return nil, errors.New("cannot create private sandbox temporary directory")
	}
	return &Session{config: c, ownedSession: owned, data: owned.path(dataName), policy: owned.path(policy), runtimeBin: bin, temporary: temporary}, nil
}

func (s *Session) Workspace() string  { return workspacePath(s.data) }
func (s *Session) Store() string      { return filepath.Join(s.control, "native-session.json") }
func (s *Session) ToolHome() string   { return filepath.Join(s.data, "home") }
func (s *Session) Temp() string       { return filepath.Join(s.temporary.path, temporaryName) }
func (s *Session) PolicyPath() string { return s.policy }
func (s *Session) Close() error {
	if s == nil || s.lock == nil {
		return nil
	}
	err := s.directory.Remove(filepath.Base(s.policy))
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	err = errors.Join(err, s.recordUse(s.config), s.removeTemporaryFiles(), s.release())
	s.lock = nil
	return err
}

func (s *Session) removeTemporaryFiles() error {
	return errors.Join(s.temporary.remove(""), s.temporary.root.Close())
}

func privateRoot(p string) (string, error) {
	clean := filepath.Clean(p)
	// Create missing owner-only parents so a default root under HOME works on
	// first start; the ancestor checks below still reject shared writable ones.
	if err := os.MkdirAll(filepath.Dir(clean), 0o700); err != nil {
		return "", errors.New("cannot create private session root parent")
	}
	if _, err := privateDirectory(filepath.Dir(clean), filepath.Base(clean)); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil || !safePath(resolved) {
		return "", errors.New("cannot resolve private session root")
	}
	for dir := filepath.Dir(resolved); ; dir = filepath.Dir(dir) {
		i, err := os.Lstat(dir)
		if err != nil || !i.IsDir() || i.Mode().Perm()&0o022 != 0 && i.Mode()&os.ModeSticky == 0 {
			return "", errors.New("session root has a shared writable ancestor")
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	if gitWorktree(resolved) {
		return "", ErrGitWorktree
	}
	return resolved, nil
}

// ErrGitWorktree rejects session storage that the client would treat as part
// of a repository.
var ErrGitWorktree = errors.New("session root must be outside any git worktree; the client would expose that repository's status, history and project instructions")

// CheckOutsideGitWorktree is a read-only check for configuration diagnostics.
// It inspects the path and its ancestors without creating anything; Open and
// OpenClient repeat it on the resolved root.
func CheckOutsideGitWorktree(p string) error {
	if !safePath(p) {
		return errors.New("session root must be an absolute path")
	}
	if gitWorktree(canonicalExisting(filepath.Clean(p))) {
		return ErrGitWorktree
	}
	return nil
}

// canonicalExisting resolves the deepest existing ancestor so a not-yet-created
// root is checked against the repository its symlinked parents point into.
func canonicalExisting(p string) string {
	for dir := p; ; dir = filepath.Dir(dir) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			rel, _ := filepath.Rel(dir, p)
			return filepath.Join(resolved, rel)
		}
		if dir == filepath.Dir(dir) {
			return p
		}
	}
}

// The trusted client collects git status, recent commits and CLAUDE.md-style
// project instructions from its working directory and ancestors before any
// tool sandbox applies, so a session under a repository leaks that repository.
func gitWorktree(dir string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// Environment never inherits the operator's HOME, configuration hooks, SSH
// agent, platform credentials, proxy settings or client session directories.
func (s *Session) Environment(values []string) []string {
	result := make([]string, 0, len(values)+12)
	for _, entry := range values {
		name, _, ok := strings.Cut(entry, "=")
		if ok && (name == "PATH" || name == "CODEX_API_KEY" || name == "ANTHROPIC_API_KEY" || name == "ANTHROPIC_BASE_URL") {
			result = append(result, entry)
		}
	}
	for key, value := range map[string]string{
		"HOME": filepath.Join(s.data, "home"), "CODEX_HOME": filepath.Join(s.data, "codex"),
		"CLAUDE_CONFIG_DIR": filepath.Join(s.data, "claude"), "TMPDIR": s.Temp(),
		"TMP": s.Temp(), "TEMP": s.Temp(),
		"XDG_CONFIG_HOME": filepath.Join(s.data, "home/.config"), "XDG_CACHE_HOME": filepath.Join(s.data, "home/.cache"),
		"XDG_DATA_HOME": filepath.Join(s.data, "home/.local/share"), "LANG": "C", "LC_ALL": "C",
	} {
		filtered := result[:0]
		for _, entry := range result {
			if !strings.HasPrefix(entry, key+"=") {
				filtered = append(filtered, entry)
			}
		}
		result = append(filtered, key+"="+value)
	}
	return result
}
