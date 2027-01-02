package hostpolicy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNextProtectedOrdinaryProfile(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, v := range []string{"valid", "ordinary", "parent", "missing", "skilled", "wrong-model", "wrong-endpoint", "other-profile", "profile-override", "undetermined", "moved-command", "raw-source"} {
			t.Run(provider+"/"+v, func(t *testing.T) {
				work, home := t.TempDir(), t.TempDir()
				if err := os.Mkdir(filepath.Join(work, ".git"), 0700); err != nil {
					t.Fatal(err)
				}
				file := "AGENTS.md"
				if provider == "claude" {
					file = "CLAUDE.md"
				}
				file = filepath.Join(work, file)
				if err := os.WriteFile(file, []byte("approved\n"), 0600); err != nil {
					t.Fatal(err)
				}
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				const base = "http://127.0.0.1:9444"
				values := map[string]string{
					"OPENLINKER_AGENT_FRESH_SESSIONS": "true", "OPENLINKER_AGENT_READONLY_MODEL": "isolated",
					"OPENLINKER_AGENT_READONLY_BASE_URL": base + "/v1", "OPENLINKER_AGENT_READONLY_ROOT": filepath.Join(t.TempDir(), "private"),
					"OPENLINKER_AGENT_INSTRUCTION_FILE": file, "OPENLINKER_SKILL_PACKAGES_DISABLED": "true",
				}
				p := Profile{Provider: provider, Workspace: work, Executable: exe, Model: "isolated", Environment: []string{"HOME=" + home}}
				if provider == "codex" {
					p.Endpoint = base + "/v1"
				} else {
					values["OPENLINKER_AGENT_CLAUDE_BASE_URL"] = base
				}
				switch v {
				case "ordinary", "parent":
					values["OPENLINKER_AGENT_FRESH_SESSIONS"] = "false"
					values["OPENLINKER_SKILL_PACKAGES_DISABLED"] = "invalid"
					values["OPENLINKER_AGENT_INSTRUCTION_FILE"] = ""
					if v == "parent" {
						values["OPENLINKER_AGENT_DELEGATION_BATCH"] = "true"
					}
				case "missing":
					delete(values, "OPENLINKER_AGENT_INSTRUCTION_FILE")
				case "skilled":
					delete(values, "OPENLINKER_SKILL_PACKAGES_DISABLED")
				case "wrong-model":
					p.Model = "unknown"
				case "wrong-endpoint":
					p.Endpoint = base + "/different"
				case "other-profile":
					p.Additional = true
				case "profile-override":
					p.Environment = append(p.Environment, "HTTP_PROXY=unverified")
				case "undetermined":
					p.Executable = provider
				case "moved-command":
					p.Executable = filepath.Join(work, "missing")
				case "raw-source":
					values["OPENLINKER_AGENT_INSTRUCTION_FILE"] = " " + file + " "
				}
				opts, err := FromEnv(func(k string) string { return values[k] })
				if err == nil {
					opts, err = opts.declared(p)
				}
				switch v {
				case "ordinary", "parent":
					if err != nil || opts.Source != nil || opts.Batch != (v == "parent") {
						t.Fatal("unprotected profile changed")
					}
				case "valid":
					if accepted, bindErr := opts.Bind(p); bindErr == nil || accepted.Source != nil {
						t.Fatal("untested native command admitted")
					}
					if err != nil || opts.Source == nil || opts.Source.Verify() != nil || opts.Source.Text() != "approved\n" || opts.Source.File() != file {
						t.Fatal("lost explicit original")
					}
					if opts.ReadOnly.Native.Provider != provider || opts.ReadOnly.Native.Executable != exe || opts.ReadOnly.Native.Workspace != work || opts.ReadOnly.Native.Instructions != "approved\n" || opts.ReadOnly.Native.InstructionFile != file || opts.ReadOnly.Native.Verify == nil {
						t.Fatal("incomplete native binding")
					}
					if err := os.WriteFile(file, []byte("different\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if opts.ReadOnly.Native.Verify() == nil {
						t.Fatal("unbound after edit")
					}
				default:
					if err == nil || opts.Source != nil {
						t.Fatal("ambiguous agent advertised")
					}
					if strings.Contains(err.Error(), file) || strings.Contains(err.Error(), "approved") {
						t.Error("disclosed original")
					}
				}
			})
		}
	}
}
