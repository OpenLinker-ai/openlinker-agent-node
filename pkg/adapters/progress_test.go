package adapters

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestAnAgentThatReportsFasterThanProgressIsStoredIsNeverHeldUp(t *testing.T) {
	storing, reported := make(chan struct{}), make(chan struct{})
	var stored []int
	report, allReported := reportInBackground(t.Context(), func(_ string, step any) error {
		<-storing
		stored = append(stored, step.(int))
		return nil
	})
	go func() {
		defer close(reported)
		for step := range 3 * maxWaitingProgress {
			_ = report("run.status.changed", step)
		}
	}()
	select {
	case <-reported:
	case <-time.After(10 * time.Second):
		t.Error("the agent waits until its progress is stored")
	}
	close(storing)
	<-reported
	allReported()
	if len(stored) < maxWaitingProgress || !slices.IsSorted(stored) || stored[maxWaitingProgress-1] != maxWaitingProgress-1 {
		t.Errorf("%d steps were stored, not the first %d in their order", len(stored), maxWaitingProgress)
	}
}

func TestAnOrderNobodyFollowsHasNoProgressToStore(t *testing.T) {
	report, allReported := reportInBackground(t.Context(), nil)
	allReported()
	if report != nil {
		t.Error("progress is prepared for an order that nobody follows")
	}
}

func TestProgressIsStoredOneAfterTheOther(t *testing.T) {
	const steps = 1000
	var storing, together, stored atomic.Int64
	report, allReported := reportInBackground(t.Context(), func(string, any) error {
		if storing.Add(1) > 1 {
			together.Add(1)
		}
		time.Sleep(10 * time.Microsecond)
		storing.Add(-1)
		stored.Add(1)
		return nil
	})
	for range steps {
		_ = report("run.status.changed", nil)
	}
	allReported()
	if together.Load() != 0 {
		t.Error("two steps were stored at the same time")
	}
	if stored.Load() != steps {
		t.Errorf("%d of %d steps were stored", stored.Load(), steps)
	}
}

func TestAStepThatIsReportedTooLateIsLeftOut(t *testing.T) {
	var stored []any
	report, allReported := reportInBackground(t.Context(), func(_ string, step any) error {
		stored = append(stored, step)
		return nil
	})
	_ = report("run.status.changed", "in time")
	allReported()
	_ = report("run.status.changed", "too late")
	if !slices.Equal(stored, []any{"in time"}) {
		t.Errorf("stored %v", stored)
	}
}
