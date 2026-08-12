package store

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adobe2api/adobe2api-go/internal/metrics"
)

type LogRecord struct {
	ID            string   `json:"id"`
	TS            float64  `json:"ts"`
	Method        string   `json:"method"`
	Path          string   `json:"path"`
	StatusCode    int      `json:"status_code"`
	DurationMS    int64    `json:"duration_ms"`
	Operation     string   `json:"operation"`
	Model         string   `json:"model,omitempty"`
	Prompt        string   `json:"prompt,omitempty"`
	PromptPreview string   `json:"prompt_preview,omitempty"`
	RequestType   string   `json:"request_type,omitempty"`
	RequestParams string   `json:"request_params,omitempty"`
	PreviewURL    string   `json:"preview_url,omitempty"`
	PreviewKind   string   `json:"preview_kind,omitempty"`
	Error         string   `json:"error,omitempty"`
	ErrorType     string   `json:"error_type,omitempty"`
	TaskStatus    string   `json:"task_status,omitempty"`
	TokenID       string   `json:"token_id,omitempty"`
	Tags          []string `json:"tags,omitempty"`
}
type LogStore struct {
	path    string
	max     int
	queue   chan LogRecord
	stop    chan struct{}
	wg      sync.WaitGroup
	mu      sync.RWMutex
	ring    []LogRecord
	dropped atomic.Int64
	metrics *metrics.Registry
}

func OpenLogStore(path string, max, queue int, m *metrics.Registry) (*LogStore, error) {
	s := &LogStore{path: path, max: max, queue: make(chan LogRecord, queue), stop: make(chan struct{}), metrics: m}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return nil, err
	}
	if f, err := os.Open(path); err == nil {
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			var row LogRecord
			if json.Unmarshal(scanner.Bytes(), &row) == nil {
				s.ring = append(s.ring, row)
				if len(s.ring) > max {
					s.ring = s.ring[len(s.ring)-max:]
				}
			}
		}
		f.Close()
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	s.wg.Add(1)
	go s.writer()
	return s, nil
}
func (s *LogStore) Add(row LogRecord) {
	select {
	case s.queue <- row:
	default:
		s.dropped.Add(1)
		s.metrics.DropLog()
	}
}
func (s *LogStore) writer() {
	defer s.wg.Done()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	batch := make([]LogRecord, 0, 64)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0640)
		if err == nil {
			w := bufio.NewWriterSize(f, 64<<10)
			for _, row := range batch {
				b, _ := json.Marshal(row)
				w.Write(b)
				w.WriteByte('\n')
			}
			w.Flush()
			f.Close()
		}
		s.mu.Lock()
		s.ring = append(s.ring, batch...)
		if len(s.ring) > s.max {
			s.ring = s.ring[len(s.ring)-s.max:]
		}
		s.mu.Unlock()
		batch = batch[:0]
	}
	for {
		select {
		case row := <-s.queue:
			batch = append(batch, row)
			if len(batch) >= 64 {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-s.stop:
			flush()
			return
		}
	}
}
func (s *LogStore) Close() { close(s.stop); s.wg.Wait() }
func (s *LogStore) List(limit, page int, prompt string, errorsOnly bool) ([]LogRecord, int) {
	if limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if page < 1 {
		page = 1
	}
	q := strings.ToLower(strings.TrimSpace(prompt))
	s.mu.RLock()
	filtered := make([]LogRecord, 0, len(s.ring))
	for _, row := range s.ring {
		if q != "" && !strings.Contains(strings.ToLower(row.Prompt), q) {
			continue
		}
		if errorsOnly && row.StatusCode < 400 && row.TaskStatus != "FAILED" {
			continue
		}
		filtered = append(filtered, row)
	}
	s.mu.RUnlock()
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].TS > filtered[j].TS })
	total := len(filtered)
	start := (page - 1) * limit
	if start >= total {
		return []LogRecord{}, total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return filtered[start:end], total
}
func (s *LogStore) Clear() error {
	s.mu.Lock()
	s.ring = nil
	s.mu.Unlock()
	return os.WriteFile(s.path, nil, 0640)
}
func (s *LogStore) Get(id string) (LogRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.ring) - 1; i >= 0; i-- {
		if s.ring[i].ID == id {
			return s.ring[i], true
		}
	}
	return LogRecord{}, false
}
func (s *LogStore) Stats(since time.Time) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total, failed, images := 0, 0, 0
	durations := []int64{}
	for _, row := range s.ring {
		if row.TS < float64(since.Unix()) {
			continue
		}
		total++
		if row.StatusCode >= 400 {
			failed++
		} else if row.PreviewKind == "image" {
			images++
		}
		durations = append(durations, row.DurationMS)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p := func(q float64) int64 {
		if len(durations) == 0 {
			return 0
		}
		return durations[int(float64(len(durations)-1)*q)]
	}
	windows := map[string]any{}
	now := time.Now()
	for key, duration := range map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour} {
		requests, succeeded, failed, unsafe := 0, 0, 0, 0
		cutoff := float64(now.Add(-duration).Unix())
		for _, row := range s.ring {
			if row.TS < cutoff || !strings.Contains(row.RequestType, "image") && !strings.Contains(row.Path, "/images/") && row.PreviewKind != "image" {
				continue
			}
			requests++
			if row.StatusCode >= 400 || row.TaskStatus == "FAILED" {
				failed++
				if strings.Contains(strings.ToLower(row.Error), "unsafe") || strings.Contains(strings.ToLower(row.Error), "content policy") {
					unsafe++
				}
			} else {
				succeeded++
			}
		}
		rate := float64(0)
		if requests > 0 {
			rate = float64(succeeded) * 100 / float64(requests)
		}
		windows[key] = map[string]any{"request_count": requests, "success_count": succeeded, "failed_count": failed, "image_unsafe_count": unsafe, "success_rate": rate}
	}
	return map[string]any{"total_requests": total, "failed_requests": failed, "generated_images": images, "duration_p50_ms": p(.5), "duration_p95_ms": p(.95), "duration_p99_ms": p(.99), "dropped_logs": s.dropped.Load(), "image_generation_windows": windows}
}
