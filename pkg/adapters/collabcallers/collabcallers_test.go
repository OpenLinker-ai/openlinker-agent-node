package collabcallers

import (
	"strings"
	"testing"
)

func TestInvitedCallersSwitch(t *testing.T) {
	const name = "OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS"
	if Feature != "collab_callers.v1" {
		t.Fatalf("unexpected Runtime feature %q", Feature)
	}
	for _, tc := range []struct {
		values []string
		want   bool
		valid  bool
	}{
		{[]string{"", " \t", "0", "false", " No ", "OFF"}, false, true},
		{[]string{"1", "true", " YeS ", "\tOn\n"}, true, true},
		{[]string{"t", "f", "2", "enabled", "true,false", "private-typo"}, false, false},
	} {
		for _, value := range tc.values {
			reads := 0
			got, err := FromEnv(func(key string) string {
				reads++
				if key != name {
					t.Fatalf("unexpected config key %q", key)
				}
				return value
			})
			if reads != 1 || got != tc.want || (err == nil) != tc.valid {
				t.Errorf("value %q: reads=%d enabled=%t err=%v", value, reads, got, err)
			}
			if err != nil && (!strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "private-typo")) {
				t.Errorf("unsafe or unactionable diagnostic: %v", err)
			}
		}
	}
}
