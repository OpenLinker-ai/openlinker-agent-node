package adapters

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

func codexRuntimeDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || !providersession.OwnedByCurrentUser(info) || info.Mode().Perm()&0o022 != 0 {
		return errors.New("unsafe Codex sandbox helper directory")
	}
	return nil
}

func codexRuntimeAliasDirs(configHome string) ([]string, error) {
	tmp := filepath.Join(configHome, "tmp")
	if err := codexRuntimeDirectory(tmp); err != nil {
		return nil, errors.New("cannot resolve Codex sandbox helper aliases")
	}
	for _, layout := range []string{"arg0-linux", "arg0"} {
		root := filepath.Join(tmp, layout)
		if err := codexRuntimeDirectory(root); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, errors.New("unsafe Codex sandbox helper root")
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) > 1024 {
			return nil, errors.New("cannot resolve Codex sandbox helper aliases")
		}
		var dirs []string
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), "codex-arg0") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if err := codexRuntimeDirectory(path); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, errors.New("unsafe Codex sandbox helper directory")
			}
			dirs = append(dirs, path)
		}
		if len(dirs) != 0 {
			return dirs, nil
		}
	}
	return nil, errors.New("cannot resolve Codex sandbox helper aliases")
}

// Codex creates locked argv0 helper symlinks before initialize. Linux restricted
// mounts need each validated alias directory and its executable target, not the
// auth home or tmp tree. Binding individual symlinks fails in bubblewrap.
func codexRuntimeFileGrants(env []string, base map[string]string, overrides map[string]json.RawMessage) error {
	filesystem := make(map[string]string, len(base))
	for path, access := range base {
		filesystem[path] = access
	}
	home, configHome := "", ""
	for _, entry := range env {
		k, v, _ := strings.Cut(entry, "=")
		if k == "HOME" {
			home = v
		}
		if k == "CODEX_HOME" {
			configHome = v
		}
	}
	if configHome == "" {
		configHome = filepath.Join(home, ".codex")
	}
	dirs, err := codexRuntimeAliasDirs(configHome)
	if err != nil {
		return err
	}
	found := false
	var executable string
	for _, aliasDir := range dirs {
		entries, err := os.ReadDir(aliasDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errors.New("cannot inspect Codex sandbox helper directory")
		}
		for _, entry := range entries {
			switch entry.Name() {
			case "codex-linux-sandbox", "codex-execve-wrapper", "apply_patch", "applypatch":
			case ".lock":
				info, err := entry.Info()
				if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || !providersession.OwnedByCurrentUser(info) || info.Mode().Perm()&0o022 != 0 {
					return errors.New("unsafe Codex sandbox helper lock")
				}
			default:
				return errors.New("Codex helper directory contains unexpected data")
			}
		}
		active := false
		for _, name := range []string{"codex-linux-sandbox", "codex-execve-wrapper", "apply_patch", "applypatch"} {
			path := filepath.Join(aliasDir, name)
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || info.Mode()&os.ModeSymlink == 0 || !providersession.OwnedByCurrentUser(info) {
				return errors.New("unsafe Codex runtime helper")
			}
			target, err := os.Stat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || !target.Mode().IsRegular() || target.Mode().Perm()&0111 == 0 || target.Mode().Perm()&0o022 != 0 {
				return errors.New("Codex runtime helper is not executable code")
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return errors.New("cannot resolve Codex helper executable")
			}
			if executable != "" && executable != resolved {
				return errors.New("ambiguous Codex sandbox helper executables")
			}
			executable = resolved
			if name == "codex-linux-sandbox" {
				active = true
			}
		}
		if active {
			found = true
			filesystem[executable] = "read"
			filesystem[aliasDir] = "read"
		}
	}
	if !found {
		return errors.New("Codex did not create its required Linux sandbox helper")
	}
	// App-server splits dotted override keys without TOML quote handling.
	// Put literal paths (including .codex) inside the JSON table value.
	raw, err := json.Marshal(filesystem)
	if err != nil {
		return err
	}
	overrides["permissions.openlinker_session.filesystem"] = raw
	return nil
}
