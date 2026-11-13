// Package metrics defines the Prometheus metrics the service exports.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics holds every collector on its own registry.
type Metrics struct {
	Registry       *prometheus.Registry
	EventsAccepted *prometheus.CounterVec
	EventsRejected *prometheus.CounterVec
	Batches        *prometheus.CounterVec
	AuthFailures   *prometheus.CounterVec
	RateLimited    *prometheus.CounterVec
	HTTPDuration   *prometheus.HistogramVec
	JobRuns        *prometheus.CounterVec
}

// New registers the service metrics and the Go runtime collectors.
func New() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		EventsAccepted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "footfall_events_accepted_total", Help: "Events stored.",
		}, []string{"app"}),
		EventsRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "footfall_events_rejected_total", Help: "Events dropped by validation.",
		}, []string{"app", "reason"}),
		Batches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "footfall_batches_total", Help: "Batches processed by outcome.",
		}, []string{"app", "result"}),
		AuthFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "footfall_auth_failures_total", Help: "Rejected attestations and assertions.",
		}, []string{"kind", "reason"}),
		RateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "footfall_rate_limited_total", Help: "Requests refused by a rate limit.",
		}, []string{"scope"}),
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "footfall_http_request_duration_seconds", Help: "Request latency.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "code"}),
		// "task", not "job": Prometheus owns the job label and would rename it to exported_job.
		JobRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "footfall_job_runs_total", Help: "Maintenance job runs by task and result.",
		}, []string{"task", "result"}),
	}
	m.Registry.MustRegister(m.EventsAccepted, m.EventsRejected, m.Batches, m.AuthFailures, m.RateLimited,
		m.HTTPDuration, m.JobRuns, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}
