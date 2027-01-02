package adapters

import (
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/agentprompt"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/skillpackages"
)

func TestNextNativeEmptySkills(t *testing.T) {
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			config := ProviderConfig{Provider: name, Original: &agentprompt.Source{}}
			empty := map[string]any{"schema_version": float64(1), "bundles": []any{}}
			valid := testPackageSnapshot(name, "extra instructions")
			if _, bundles, err := skillpackages.Decode(valid, name); err != nil || len(bundles) != 1 {
				t.Fatal("expected real valid package")
			}
			for _, s := range []any{nil, empty} {
				run, err := loadSkillPackages(t.Context(), RunContext{PackageSnapshot: s}, name, t.TempDir(), config)
				if err != nil || len(run.LoadedSkillPackages) != 0 || run.SkillPackagesDigest != "" {
					t.Error("no assigned package should remain unmodified")
				}
			}
			for _, s := range []any{valid, map[string]any{"schema_version": 1, "bundles": nil}, map[string]any{"schema_version": 1}, map[string]any{"schema_version": 2, "bundles": []any{}}, map[string]any{"schema_version": 1, "bundles": true}} {
				if _, err := loadSkillPackages(t.Context(), RunContext{PackageSnapshot: s}, name, t.TempDir(), config); err == nil {
					t.Error("assigned or malformed package allowed")
				}
			}
			if _, err := loadSkillPackages(t.Context(), RunContext{PackageSnapshot: empty, LoadedSkillPackages: []skillpackages.Package{{Name: "unexpected"}}}, name, t.TempDir(), config); err == nil {
				t.Fatal("preloaded instruction source permitted")
			}
		})
	}
}
