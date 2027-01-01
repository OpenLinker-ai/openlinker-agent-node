package skillpackages_test

import (
	"encoding/json"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/skillpackages"
)

func TestACacheCanBeComparedAndStoredByItsConsumers(t *testing.T) {
	shared := skillpackages.Cache{Directory: "/srv/skills", GroupID: 1500}
	known := map[skillpackages.Cache]string{{}: "own", shared: "shared"}
	if shared == (skillpackages.Cache{}) || known[skillpackages.Cache{Directory: "/srv/skills", GroupID: 1500}] != "shared" {
		t.Fatalf("a cache is not told apart from another one: %v", known)
	}
	raw, err := json.Marshal(shared)
	if err != nil || string(raw) != `{"Directory":"/srv/skills","GroupID":1500}` {
		t.Fatalf("a stored cache changed: %s %v", raw, err)
	}
}
