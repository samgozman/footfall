package jobs

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/metrics"
	"github.com/samgozman/footfall/internal/store/storetest"
)

func TestRunTurnsAPanicIntoAFailedJob(t *testing.T) {
	s := &Scheduler{
		Store: storetest.New(t), Metrics: metrics.New(), Logger: slog.New(slog.DiscardHandler), Now: time.Now,
	}
	ok := s.run(t.Context(), "test.panics", time.Hour, func(context.Context, time.Time) error { panic("boom") })
	if ok {
		t.Fatal("run reported a panicking job as done")
	}
}
