package wirejson

import (
	"strings"
	"testing"
)

func TestNextStrictWire(t *testing.T) {
	for _, raw := range []string{`{"a":"ok","b":{"a":"ok"}}`, `[{"x":true},{"x":1}]`, `{"name":"\ud83d\ude42"}`, `{"name":"\\ud800"}`, `"🎹"`} {
		if !Valid([]byte(raw)) {
			t.Errorf("rejected %s", raw)
		}
	}
	for i, raw := range []string{`{"x":1,"x":2}`, `{"x":1,"\u0078":2}`, `[{"a":{"b":1,"b":1}}]`, `{"x":"\ud800"}`, `{"x":"\udfff"}`, `"\ud800\u0001"`, `{"x":1}false`, `{"x":}`, `[]]`, `{"x":"` + string([]byte{255}) + `"}`, strings.Repeat("[", 256) + strings.Repeat("]", 256)} {
		if Valid([]byte(raw)) {
			t.Errorf("accepted ambiguous JSON %d", i)
		}
	}
}
