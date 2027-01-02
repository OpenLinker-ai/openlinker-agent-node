package readonly

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

func TestNextReadOnlyChildStopEvidence(t *testing.T) {
	for _, mode := range []string{"never_sent", "lost_response", "truncated", "canceled", "finished_failure", "finished"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == "GET" {
					fmt.Fprint(w, `{"id":"isolated-test"}`)
					return
				}
				posts.Add(1)
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error("request did not arrive")
				}
				switch mode {
				case "lost_response":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
				case "truncated":
					w.Header().Set("Content-Length", "200")
					fmt.Fprint(w, "{}")
				case "canceled":
					cancel()
					<-r.Context().Done()
				case "finished_failure":
					w.WriteHeader(403)
					fmt.Fprint(w, `{"error":"denied"}`)
				case "finished":
					fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"answer"}}]}`)
				}
			}))
			defer server.Close()
			client := nextOpen(t, Config{Child: true, Root: filepath.Join(t.TempDir(), "private"), BaseURL: server.URL + "/v1", Model: "isolated-test"})
			r := nextRequest()
			r.Session = nil
			r.Child = true
			if mode == "never_sent" {
				cancel()
			}
			output, err := client.Execute(ctx, r)
			uncertain := mode == "lost_response" || mode == "truncated" || mode == "canceled"
			if (mode == "finished") != (err == nil && output == "answer") || uncertain != errors.Is(err, openlinker.ErrRuntimeStopUnconfirmed) {
				t.Fatalf("incorrect stop proof %v", err)
			}
			if mode == "never_sent" && posts.Load() != 0 || mode != "never_sent" && posts.Load() != 1 {
				t.Fatal("wrong number of requests")
			}
		})
	}
}
