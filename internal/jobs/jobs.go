// Package jobs runs the periodic jobs of the workspace service. A job is a name, an interval and a function; add one to the
// list in cmd/workspace and Run does the rest: first run at once, then every interval, one at a time per job,
// a failure or a panic is logged and the next run goes on. Jobs must be safe with several workers (idempotent).
package jobs

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Job is one periodic task. Run returns how many things it did (rows deleted, for example); only a positive count is logged.
type Job struct {
	Name  string
	Every time.Duration
	Run   func(ctx context.Context) (int64, error)
}

// Run starts every job in its own loop and returns when ctx is done and the loops have stopped.
func Run(ctx context.Context, log *zap.Logger, list ...Job) {
	var wg sync.WaitGroup
	for _, j := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop(ctx, log.With(zap.String("job", j.Name)), j)
		}()
	}
	wg.Wait()
}

func loop(ctx context.Context, log *zap.Logger, j Job) {
	t := time.NewTicker(j.Every)
	defer t.Stop()
	for {
		once(ctx, log, j)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func once(ctx context.Context, log *zap.Logger, j Job) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("job panicked", zap.String("panic", fmt.Sprint(r)))
		}
	}()
	if ctx.Err() != nil {
		return
	}
	n, err := j.Run(ctx)
	switch {
	case err != nil:
		log.Warn("job failed", zap.Error(err))
	case n > 0:
		log.Info("job done", zap.Int64("count", n))
	}
}
