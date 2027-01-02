package agentprompt

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNextOriginalInstructions(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, variant := range []string{"exact", "absent", "different", "other-workspace", "not-approved", "indirect", "writable", "empty", "invalid", "import", "too-long", "overridden", "inherited", "global", "project", "proxy", "endpoint", "changed", "replaced", "later-rule", "later-global", "later-binary", "later-workspace", "global-skills", "workspace-mcp"} {
			t.Run(provider+"/"+variant, func(t *testing.T) {
				name, extra, settings, homeDir := "AGENTS.md", "AGENTS.override.md", ".codex", "CODEX_HOME"
				if provider == "claude" {
					name, extra, settings, homeDir = "CLAUDE.md", "CLAUDE.local.md", ".claude", "CLAUDE_CONFIG_DIR"
				}
				root, home := t.TempDir(), t.TempDir()
				workspace := filepath.Join(root, "agent")
				mkdir := func(p string) {
					if err := os.Mkdir(p, 0700); err != nil {
						t.Fatal(err)
					}
				}
				write := func(p, v string) {
					if err := os.WriteFile(p, []byte(v), 0600); err != nil {
						t.Fatal(err)
					}
				}
				mkdir(workspace)
				mkdir(filepath.Join(root, ".git"))
				mkdir(filepath.Join(home, settings))
				file, bin := filepath.Join(workspace, name), filepath.Join(root, "command")
				write(bin, "fixture")
				if err := os.Chmod(bin, 0700); err != nil {
					t.Fatal(err)
				}
				const text = "  按原文保留格式。\nsecond line\n"
				env := []string{"HOME=" + home, homeDir + "=" + filepath.Join(home, settings)}
				write(file, text)
				switch variant {
				case "absent":
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
				case "different":
					file = filepath.Join(workspace, "OTHER.md")
					write(file, text)
				case "other-workspace":
					file = filepath.Join(t.TempDir(), name)
					write(file, text)
				case "not-approved":
					file = ""
				case "indirect":
					if err := os.Rename(file, file+"-old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(file+"-old", file); err != nil {
						t.Fatal(err)
					}
				case "writable":
					if err := os.Chmod(file, 0666); err != nil {
						t.Fatal(err)
					}
				case "empty":
					write(file, " \t\n")
				case "invalid":
					write(file, "\xff")
				case "import":
					write(file, "earlier\n@./supplement.md\n")
				case "too-long":
					write(file, strings.Repeat("x", 65537))
				case "overridden":
					write(filepath.Join(workspace, extra), "other")
				case "inherited":
					write(filepath.Join(root, name), "other")
				case "global":
					write(filepath.Join(home, settings, name), "other")
				case "global-skills":
					mkdir(filepath.Join(home, ".agents"))
					mkdir(filepath.Join(home, ".agents", "skills"))
				case "workspace-mcp":
					write(filepath.Join(workspace, ".mcp.json"), "other")
				case "project":
					mkdir(filepath.Join(workspace, settings))
				case "proxy":
					env = append(env, "https_proxy=unverified")
				case "endpoint":
					env = append(env, "ANTHROPIC_BASE_URL=https://conflict.invalid", "OPENAI_BASE_URL=https://conflict.invalid")
				}
				src, err := OpenSource(provider, workspace, file, bin, env)
				late := strings.HasPrefix(variant, "later-") || variant == "changed" || variant == "replaced"
				if !late && variant != "exact" {
					if err == nil || src != nil {
						t.Error("unconfirmed source admitted")
					}
					if err != nil && (strings.Contains(err.Error(), file) && file != "" || strings.Contains(err.Error(), text)) {
						t.Error("source details disclosed")
					}
					return
				}
				if err != nil || src.Verify() != nil || src.Text() != text || src.File() != file {
					t.Fatal("operator source lost")
				}
				switch variant {
				case "changed":
					write(file, "replacement")
				case "replaced":
					write(file+".new", text)
					if err := os.Rename(file+".new", file); err != nil {
						t.Fatal(err)
					}
				case "later-rule":
					write(filepath.Join(workspace, extra), "changed")
				case "later-global":
					write(filepath.Join(home, settings, name), "other")
				case "later-binary":
					write(bin+".new", "changed")
					if err := os.Rename(bin+".new", bin); err != nil {
						t.Fatal(err)
					}
				case "later-workspace":
					if err := os.Rename(workspace, workspace+".new"); err != nil {
						t.Fatal(err)
					}
					mkdir(workspace)
					write(file, text)
				}
				if late {
					if src.Verify() == nil {
						t.Fatal("source drift accepted")
					}
					return
				}
				if provider == "codex" {
					cfg := map[string]json.RawMessage{}
					src.Codex(cfg)
					var got string
					if json.Unmarshal(cfg["developer_instructions"], &got) != nil || got != text || string(cfg["project_doc_max_bytes"]) != "0" {
						t.Error("ordinary Codex missing approved instructions")
					}
				} else if !slices.Equal(src.Claude(), []string{"--append-system-prompt-file", file}) {
					t.Error("ordinary Claude missing approved instructions")
				}
			})
		}
	}
}
