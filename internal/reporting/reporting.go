// Package reporting sends errors, panics and job check-ins to Sentry.
// It is off unless a DSN is configured, and it never sends request or user data:
// events carry the error, its stack, the release and a few fixed tags.
package reporting

import (
	"maps"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
)

// flushTimeout bounds how long shutdown waits for queued events.
const flushTimeout = 2 * time.Second

// Options configure the Sentry client.
type Options struct {
	DSN         string
	Environment string
	Release     string
	// Transport replaces the network transport; tests only.
	Transport sentry.Transport
}

// Init starts the Sentry client when a DSN is set. The returned flush waits for queued events.
func Init(o Options) (flush func(), err error) {
	// sentry.Init falls back to $SENTRY_DSN when the DSN is empty, so never call it without one.
	if o.DSN == "" {
		return func() {}, nil
	}
	err = sentry.Init(sentry.ClientOptions{
		Dsn:            o.DSN,
		Environment:    o.Environment,
		Release:        o.Release,
		MaxBreadcrumbs: -1,
		BeforeSend:     scrub,
		Transport:      o.Transport,
	})
	if err != nil {
		return func() {}, err
	}
	return func() { sentry.Flush(flushTimeout) }, nil
}

// keptContexts are the SDK's own runtime contexts; anything else could have been set from a request.
var keptContexts = map[string]bool{"device": true, "os": true, "runtime": true, "trace": true}

// scrub drops everything that could identify a client, whatever set it.
func scrub(e *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	e.Request = nil
	e.User = sentry.User{}
	e.Breadcrumbs = nil
	e.Attachments = nil
	maps.DeleteFunc(e.Contexts, func(k string, _ sentry.Context) bool { return !keptContexts[k] })
	return e
}

// CaptureError reports err with tags. It does nothing when Sentry is off.
func CaptureError(err error, tags map[string]string) {
	if err == nil {
		return
	}
	hub := sentry.CurrentHub().Clone()
	hub.ConfigureScope(func(s *sentry.Scope) { s.SetTags(tags) })
	hub.CaptureException(err)
}

// CapturePanic reports a recovered panic value with tags.
func CapturePanic(v any, tags map[string]string) {
	hub := sentry.CurrentHub().Clone()
	hub.ConfigureScope(func(s *sentry.Scope) { s.SetTags(tags) })
	hub.Recover(v)
}

// CheckIn records one finished run of a scheduled job for Sentry cron monitoring.
// The monitor is created on first check-in with an interval of every.
func CheckIn(job string, every time.Duration, took time.Duration, err error) {
	status := sentry.CheckInStatusOK
	if err != nil {
		status = sentry.CheckInStatusError
	}
	sentry.CaptureCheckIn(&sentry.CheckIn{MonitorSlug: MonitorSlug(job), Status: status, Duration: took},
		&sentry.MonitorConfig{
			Schedule: sentry.IntervalSchedule(int64(every/time.Hour), sentry.MonitorScheduleUnitHour),
			// Jobs are polled every few minutes and daily steps wait for the ones before them.
			CheckInMargin: 30,
			MaxRuntime:    60,
		})
}

// MonitorSlug turns a job name such as daily.batch_cleanup into footfall-daily-batch-cleanup.
func MonitorSlug(job string) string {
	return "footfall-" + strings.NewReplacer(".", "-", "_", "-").Replace(job)
}
