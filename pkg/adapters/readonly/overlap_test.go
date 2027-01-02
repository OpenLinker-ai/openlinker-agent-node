package readonly

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type interval struct {
	Start, End, Uncertainty int64
	Clock                   string
}

func overlap(a, b interval) (int64, int64, string) {
	if a.Clock == "" || a.Clock != b.Clock || a.Uncertainty < 0 || b.Uncertainty < 0 || a.End < a.Start || b.End < b.Start {
		return 0, 0, "unknown"
	}
	lo := min(a.End-a.Uncertainty, b.End-b.Uncertainty) - max(a.Start+a.Uncertainty, b.Start+b.Uncertainty)
	hi := min(a.End+a.Uncertainty, b.End+b.Uncertainty) - max(a.Start-a.Uncertainty, b.Start-b.Uncertainty)
	if lo > 0 {
		return lo, hi, "overlap"
	}
	if hi <= 0 {
		return lo, hi, "sequential"
	}
	return lo, hi, "unknown"
}

func TestNextD3ClockBounds(t *testing.T) {
	a := interval{110, 150, 2, "same"}
	for _, tc := range []struct {
		b     interval
		state string
	}{
		{interval{140, 190, 3, "same"}, "overlap"},
		{interval{150, 190, 3, "same"}, "unknown"},
		{interval{155, 190, 3, "same"}, "sequential"},
		{interval{140, 190, -1, "same"}, "unknown"},
		{interval{140, 190, 3, "other"}, "unknown"},
		{interval{146, 145, 1, "same"}, "unknown"},
	} {
		lo, hi, got := overlap(a, tc.b)
		if got != tc.state || got == "overlap" && (lo != 5 || hi != 15) {
			t.Errorf("bounds %d %d %s", lo, hi, got)
		}
	}
}

func TestNextD3RealConsumerIntervals(t *testing.T) {
	for _, parallel := range []bool{true, false} {
		t.Run(fmt.Sprintf("parallel=%v", parallel), func(t *testing.T) {
			start := time.Now()
			type observation struct {
				span     interval
				checksum [32]byte
			}
			measures := make(chan observation, 2)
			arrived, release := make(chan struct{}, 2), make(chan struct{})
			words := strings.Repeat("check segment 题 ", 150)
			consumer := func(id string) (*Client, Request) {
				model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == "GET" {
						fmt.Fprint(w, `{"id":"isolated-test"}`)
						return
					}
					raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					if err != nil || !strings.Contains(string(raw), words) {
						t.Error("workload not delivered")
						w.WriteHeader(400)
						return
					}
					if parallel {
						arrived <- struct{}{}
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					begin := time.Since(start).Nanoseconds()
					digest := sha256.Sum256(raw)
					for range 300000 {
						digest = sha256.Sum256(digest[:])
					}
					end := time.Since(start).Nanoseconds()
					measures <- observation{interval{begin, end, 100_000, "process-monotonic"}, digest}
					fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"%x"}}]}`, digest)
				}))
				t.Cleanup(model.Close)
				c := Config{Child: true, BaseURL: model.URL + "/v1", Model: "isolated-test", Root: filepath.Join(t.TempDir(), "private")}
				r := nextRequest()
				r.Input = map[string]any{"message": words}
				r.Session = nil
				r.Child = true
				r.Attempt.AttemptID = "attempt-" + id
				r.Attempt.AgentID = id
				r.Attempt.NodeID = "instance-" + id
				return nextOpen(t, c), r
			}
			c1, r1 := consumer("one")
			c2, r2 := consumer("two")
			var wg sync.WaitGroup
			execute := func(c *Client, r Request) {
				s, err := c.Execute(t.Context(), r)
				if err != nil || len(s) != 64 {
					t.Errorf("work failed: %v", err)
				}
			}
			if parallel {
				wg.Go(func() { execute(c1, r1) })
				wg.Go(func() { execute(c2, r2) })
				for range 2 {
					select {
					case <-arrived:
					case <-time.After(5 * time.Second):
						close(release)
						t.Fatal("missing real work")
					}
				}
				close(release)
				wg.Wait()
			} else {
				execute(c1, r1)
				execute(c2, r2)
			}
			if len(measures) != 2 {
				t.Fatal("missing observations")
			}
			a, b := <-measures, <-measures
			low, high, state := overlap(a.span, b.span)
			if a.checksum != b.checksum || state != map[bool]string{true: "overlap", false: "sequential"}[parallel] {
				t.Errorf("intervals %s %d %d", state, low, high)
			}
			evidence, err := json.Marshal(map[string]any{"accounts": 1, "instances": 2, "attempts": 2, "work": []interval{a.span, b.span}, "lower_ns": low, "upper_ns": high, "observed": state})
			if err != nil {
				t.Fatal(err)
			}
			t.Log(string(evidence))
		})
	}
}
