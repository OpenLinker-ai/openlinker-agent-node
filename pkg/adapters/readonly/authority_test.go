package readonly

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNextHistoryAndAttemptLimits(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	for i, edit := range []func(*Request){
		func(r *Request) { r.Session.RootRef = "file://bad" },
		func(r *Request) { r.Session.IsolationRef = strings.Repeat("a", 129) },
		func(r *Request) { r.Session.TurnRef = "bad name" },
		func(r *Request) { r.Session.AudienceRef = "bad/name" },
		func(r *Request) { r.Attempt.WorkerID = "" },
		func(r *Request) { r.Attempt.RunID = "" },
		func(r *Request) {
			r.Session.History = []openlinker.RuntimeSessionMessage{{Role: "user", Text: "unanswered"}}
		},
		func(r *Request) {
			r.Session.History = []openlinker.RuntimeSessionMessage{{Role: "assistant", Text: "a"}, {Role: "user", Text: "b"}}
		},
		func(r *Request) {
			r.Session.History = []openlinker.RuntimeSessionMessage{{Role: "user", Text: "a"}, {Role: "assistant", Text: " "}}
		},
		func(r *Request) {
			for range 11 {
				r.Session.History = append(r.Session.History, openlinker.RuntimeSessionMessage{Role: "user", Text: "a"}, openlinker.RuntimeSessionMessage{Role: "assistant", Text: "b"})
			}
		},
		func(r *Request) {
			for range 5 {
				r.Session.History = append(r.Session.History, openlinker.RuntimeSessionMessage{Role: "user", Text: strings.Repeat("界", 3500)}, openlinker.RuntimeSessionMessage{Role: "assistant", Text: strings.Repeat("界", 3500)})
			}
		},
	} {
		r := nextRequest()
		r.Confirm = func(context.Context, string, string) error { t.Errorf("bad confirmation %d", i); return nil }
		edit(&r)
		if _, err := client.Execute(t.Context(), r); err == nil {
			t.Errorf("accepted malformed scope %d", i)
		}
	}
	r := nextRequest()
	r.Input = openlinker.RuntimeJSONMap{"message": "SDK map"}
	if _, err := client.Execute(t.Context(), r); err != nil || len(p.calls()) != 1 {
		t.Fatal("safe SDK input failed", err)
	}
}

func TestNextFilesCannotSurviveOrBypassRetirement(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	r, values := nextFiles(t)
	r.Receive = func(ctx context.Context, receive func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
		return nextFeed(ctx, r, values, receive)
	}
	if _, err := client.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	path := nextReceiptFiles(t, c)[0]
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	nextOpen(t, c)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("expired evidence remained")
	}
	root := filepath.Join(c.Root, "receipts")
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Symlink(other, root); err != nil {
		t.Fatal(err)
	}
	r.Attempt.AttemptID = "other"
	r.Receive = func(context.Context, func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
		t.Fatal("claimed bytes without usable evidence root")
		return nil
	}
	if _, err := client.Execute(t.Context(), r); err == nil || len(p.calls()) != 1 {
		t.Fatal("bypassed evidence protection")
	}
	if items, err := os.ReadDir(other); err != nil || len(items) != 0 {
		t.Fatal("wrote through symlink")
	}
}

func TestNextFilesRejectNoncanonicalPNGAndModifiedRoot(t *testing.T) {
	p, c := nextModel(t)
	client := nextOpen(t, c)
	for i, mode := range []string{"suffix", "animated", "metadata", "readonly", "nul"} {
		r, v := nextFiles(t)
		r.Attempt.AttemptID = mode
		index := 2
		switch mode {
		case "suffix":
			v[2] = append(v[2], []byte("extra")...)
		case "animated", "metadata":
			typ := map[string]string{"animated": "acTL", "metadata": "tEXt"}[mode]
			pos := 8 + 12 + int(binary.BigEndian.Uint32(v[2][8:]))
			v[2] = bytes.Join([][]byte{v[2][:pos], make([]byte, 4), []byte(typ), make([]byte, 4), v[2][pos:]}, nil)
		case "readonly":
			if err := os.Chmod(c.Root, 0500); err != nil {
				t.Fatal(err)
			}
		case "nul":
			index = 3
			v[3] = []byte("text\x00embedded")
		}
		r.Session.Inputs[index].SHA256 = nextDigest(v[index])
		r.Session.Inputs[index].SizeBytes = int64(len(v[index]))
		r.Receive = func(ctx context.Context, receive func(context.Context, openlinker.RuntimeReadOnlyInput, int64, []byte) error) error {
			if mode == "readonly" {
				t.Fatal("claimed bytes with invalid root")
			}
			return nextFeed(ctx, r, v, receive)
		}
		if _, err := client.Execute(t.Context(), r); err == nil {
			t.Errorf("accepted malformed body %d", i)
		}
		if err := os.Chmod(c.Root, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.calls()) != 0 {
		t.Fatal("invalid material reached model")
	}
}
