package adapters

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCodexRuntimeGrantsOnlyValidatedCode(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".codex")
	dir := filepath.Join(config, "tmp", "arg0", "codex-arg0-fixture")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	code := filepath.Join(t.TempDir(), "client")
	if err := os.WriteFile(code, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "codex-linux-sandbox")
	if err := os.Symlink(code, alias); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{":minimal": "read", "/private-session": "write"}
	overrides := map[string]json.RawMessage{}
	if err := codexRuntimeFileGrants([]string{"HOME=" + home}, base, overrides); err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(overrides["permissions.openlinker_session.filesystem"], &got); err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(code)
	want := map[string]string{":minimal": "read", "/private-session": "write", dir: "read", resolved: "read"}
	if !reflect.DeepEqual(got, want) || len(base) != 2 {
		t.Fatalf("grant widened or base mutated: %#v / %#v", got, base)
	}
	// Unexpected files, including auth/history, must never be exposed by the
	// directory mount. The app-server still owns the directory's lifetime.
	for _, name := range []string{"auth.json", "history.jsonl", ".lock"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := codexRuntimeFileGrants([]string{"CODEX_HOME=" + config}, base, map[string]json.RawMessage{}); err == nil {
			t.Fatalf("accepted unexpected helper data %s", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alias, []byte("not an alias"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := codexRuntimeFileGrants([]string{"HOME=" + home}, base, map[string]json.RawMessage{}); err == nil {
		t.Fatal("accepted non-symlink helper")
	}
}

func TestCodexLinuxRuntimeHelperLayouts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roots []string
		want  string
	}{
		{"legacy", []string{"arg0"}, "arg0"},
		{"current", []string{"arg0-linux"}, "arg0-linux"},
		{"current_over_legacy", []string{"arg0", "arg0-linux"}, "arg0-linux"},
		{"unrelated_platform", []string{"arg0-darwin", "arg0"}, "arg0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			code := filepath.Join(t.TempDir(), "codex")
			if err := os.WriteFile(code, []byte("fixture"), 0700); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{":minimal": "read"}
			resolved, err := filepath.EvalSymlinks(code)
			if err != nil {
				t.Fatal(err)
			}
			want[resolved] = "read"
			for _, root := range tc.roots {
				for _, name := range []string{"codex-arg0-one", "codex-arg0-two"} {
					dir := filepath.Join(config, "tmp", root, name)
					if err := os.MkdirAll(dir, 0755); err != nil {
						t.Fatal(err)
					}
					for _, alias := range []string{"codex-linux-sandbox", "apply_patch", "applypatch"} {
						if err := os.Symlink(code, filepath.Join(dir, alias)); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0644); err != nil {
						t.Fatal(err)
					}
					if root == tc.want {
						want[dir] = "read"
					}
				}
			}
			overrides := map[string]json.RawMessage{}
			if err := codexRuntimeFileGrants([]string{"CODEX_HOME=" + config}, map[string]string{":minimal": "read"}, overrides); err != nil {
				t.Fatal(err)
			}
			var got map[string]string
			if err := json.Unmarshal(overrides["permissions.openlinker_session.filesystem"], &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("incorrect helper grants: %v %v", got, err)
			}
		})
	}
}

func TestCodexLinuxHelperRejectsUnsafeLayoutWithoutLegacyFallback(t *testing.T) {
	for _, kind := range []string{"link_tmp", "link_root", "link_child", "write_root", "write_child", "write_binary", "link_lock", "private_data", "another_binary", "non_link", "ambiguous_parallel"} {
		t.Run(kind, func(t *testing.T) {
			config := t.TempDir()
			tmp := filepath.Join(config, "tmp")
			root := filepath.Join(tmp, "arg0-linux")
			child := filepath.Join(root, "codex-arg0-current")
			legacy := filepath.Join(tmp, "arg0", "codex-arg0-legacy")
			code := filepath.Join(t.TempDir(), "codex")
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(os.WriteFile(code, []byte("fixture"), 0700))
			for _, p := range []string{child, legacy} {
				check(os.MkdirAll(p, 0700))
				check(os.Symlink(code, filepath.Join(p, "codex-linux-sandbox")))
			}
			switch kind {
			case "link_tmp", "link_root", "link_child":
				p := map[string]string{"link_tmp": tmp, "link_root": root, "link_child": child}[kind]
				check(os.Rename(p, p+".moved"))
				check(os.Symlink(p+".moved", p))
			case "write_root", "write_child", "write_binary":
				check(os.Chmod(map[string]string{"write_root": root, "write_child": child, "write_binary": code}[kind], 0777))
			case "link_lock":
				check(os.Symlink(code, filepath.Join(child, ".lock")))
			case "private_data":
				check(os.WriteFile(filepath.Join(child, "private"), []byte("fixture"), 0600))
			case "another_binary", "ambiguous_parallel":
				other := filepath.Join(t.TempDir(), "different")
				check(os.WriteFile(other, []byte("other"), 0700))
				path := filepath.Join(child, "applypatch")
				if kind == "ambiguous_parallel" {
					dir := filepath.Join(root, "codex-arg0-other")
					check(os.Mkdir(dir, 0700))
					path = filepath.Join(dir, "codex-linux-sandbox")
				}
				check(os.Symlink(other, path))
			case "non_link":
				check(os.WriteFile(filepath.Join(child, "applypatch"), []byte("other"), 0700))
			}
			overrides := map[string]json.RawMessage{}
			if err := codexRuntimeFileGrants([]string{"CODEX_HOME=" + config}, nil, overrides); err == nil || len(overrides) != 0 {
				t.Fatalf("unsafe helper layout was accepted: %v", err)
			}
		})
	}
}

func TestCodexRuntimeGrantsFollowTheHelperDirectoryLayout(t *testing.T) {
	code := filepath.Join(t.TempDir(), "client")
	if err := os.WriteFile(code, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(code)
	if err != nil {
		t.Fatal(err)
	}
	for _, layout := range [][]string{{"arg0"}, {"arg0-linux"}, {"arg0", "arg0-linux"}} {
		config := t.TempDir()
		want := map[string]string{":minimal": "read", resolved: "read"}
		for _, name := range layout {
			directory := filepath.Join(config, "tmp", name, "codex-arg0fixture")
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(code, filepath.Join(directory, "codex-linux-sandbox")); err != nil {
				t.Fatal(err)
			}
			if name == layout[len(layout)-1] {
				want[directory] = "read"
			}
		}
		if err := os.Mkdir(filepath.Join(config, "tmp", "plugins"), 0o700); err != nil {
			t.Fatal(err)
		}
		overrides := map[string]json.RawMessage{}
		if err := codexRuntimeFileGrants([]string{"CODEX_HOME=" + config}, map[string]string{":minimal": "read"}, overrides); err != nil {
			t.Fatalf("%v: %v", layout, err)
		}
		var got map[string]string
		if err := json.Unmarshal(overrides["permissions.openlinker_session.filesystem"], &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: grants %#v, want %#v (%v)", layout, got, want, err)
		}
	}
	linked := t.TempDir()
	if err := os.Mkdir(filepath.Join(linked, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(linked, "tmp", "arg0")); err != nil {
		t.Fatal(err)
	}
	if err := codexRuntimeFileGrants([]string{"CODEX_HOME=" + linked}, nil, map[string]json.RawMessage{}); err == nil {
		t.Fatal("followed a linked helper directory")
	}
}
