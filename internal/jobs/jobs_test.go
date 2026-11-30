package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestRunRunsAtOnceThenEveryIntervalAndSurvivesFailures(t *testing.T) {
	var ok, bad, boom atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, zap.NewNop(),
			Job{Name: "ok", Every: 10 * time.Millisecond, Run: func(context.Context) (int64, error) { ok.Add(1); return 1, nil }},
			Job{Name: "bad", Every: 10 * time.Millisecond, Run: func(context.Context) (int64, error) { bad.Add(1); return 0, errors.New("x") }},
			Job{Name: "boom", Every: 10 * time.Millisecond, Run: func(context.Context) (int64, error) { boom.Add(1); panic("x") }},
		)
		close(done)
	}()
	deadline := time.After(2 * time.Second)
	for ok.Load() < 3 || bad.Load() < 3 || boom.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("runs: ok %d bad %d boom %d", ok.Load(), bad.Load(), boom.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}
