package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Registry struct {
	started     time.Time
	requests    atomic.Int64
	failed      atomic.Int64
	outputs     atomic.Int64
	rateLimited atomic.Int64
	retries     atomic.Int64
	bytesIn     atomic.Int64
	bytesOut    atomic.Int64
	droppedLogs atomic.Int64
	mu          sync.Mutex
	stages      map[string]int64
	durations   map[string][]float64
}

func New() *Registry {
	return &Registry{started: time.Now(), stages: map[string]int64{}, durations: map[string][]float64{}}
}
func (r *Registry) Request(failed bool) {
	r.requests.Add(1)
	if failed {
		r.failed.Add(1)
	}
}
func (r *Registry) Output()          { r.outputs.Add(1) }
func (r *Registry) RateLimit()       { r.rateLimited.Add(1) }
func (r *Registry) Retry()           { r.retries.Add(1) }
func (r *Registry) BytesIn(n int64)  { r.bytesIn.Add(n) }
func (r *Registry) BytesOut(n int64) { r.bytesOut.Add(n) }
func (r *Registry) DropLog()         { r.droppedLogs.Add(1) }
func (r *Registry) Stage(name string, delta int64) {
	r.mu.Lock()
	r.stages[name] += delta
	if r.stages[name] < 0 {
		r.stages[name] = 0
	}
	r.mu.Unlock()
}
func (r *Registry) Observe(name string, d time.Duration) {
	r.mu.Lock()
	values := append(r.durations[name], d.Seconds())
	if len(values) > 4096 {
		values = values[len(values)-4096:]
	}
	r.durations[name] = values
	r.mu.Unlock()
}
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	copyV := append([]float64(nil), values...)
	sort.Float64s(copyV)
	i := int(float64(len(copyV)-1) * p)
	return copyV[i]
}
func (r *Registry) Snapshot() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	stages := map[string]int64{}
	for k, v := range r.stages {
		stages[k] = v
	}
	latency := map[string]any{}
	for k, v := range r.durations {
		latency[k] = map[string]float64{"p50": percentile(v, .5), "p95": percentile(v, .95), "p99": percentile(v, .99)}
	}
	return map[string]any{"uptime_seconds": int64(time.Since(r.started).Seconds()), "requests_total": r.requests.Load(), "failed_total": r.failed.Load(), "outputs_total": r.outputs.Load(), "rate_limited_total": r.rateLimited.Load(), "retries_total": r.retries.Load(), "bytes_in_total": r.bytesIn.Load(), "bytes_out_total": r.bytesOut.Load(), "dropped_logs_total": r.droppedLogs.Load(), "stages": stages, "latency_seconds": latency}
}
func (r *Registry) Prometheus(w io.Writer) {
	s := r.Snapshot()
	fields := []struct {
		name  string
		value any
	}{{"adobe2api_requests_total", s["requests_total"]}, {"adobe2api_requests_failed_total", s["failed_total"]}, {"adobe2api_outputs_total", s["outputs_total"]}, {"adobe2api_rate_limited_total", s["rate_limited_total"]}, {"adobe2api_retries_total", s["retries_total"]}, {"adobe2api_bytes_in_total", s["bytes_in_total"]}, {"adobe2api_bytes_out_total", s["bytes_out_total"]}, {"adobe2api_logs_dropped_total", s["dropped_logs_total"]}, {"adobe2api_uptime_seconds", s["uptime_seconds"]}}
	for _, f := range fields {
		fmt.Fprintf(w, "# TYPE %s counter\n%s %v\n", f.name, f.name, f.value)
	}
	stages := s["stages"].(map[string]int64)
	keys := make([]string, 0, len(stages))
	for k := range stages {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "adobe2api_stage_active{stage=%q} %d\n", strings.ToLower(k), stages[k])
	}
}
