package scheduler

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adobe2api/adobe2api-go/internal/adobe"
	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
	"github.com/adobe2api/adobe2api-go/internal/store"
)

type Source struct {
	Path string
	MIME string
	Size int64
}
type Request struct {
	ID            string
	Index         int
	Options       adobe.GenerateOptions
	Sources       []Source
	Delivery      string
	PublicBaseURL string
	GeneratedDir  string
	Transparent   bool
	DirectMask    bool
}
type Result struct {
	URL     string `json:"url,omitempty"`
	Bytes   []byte `json:"-"`
	JobID   string `json:"job_id,omitempty"`
	TokenID string `json:"token_id,omitempty"`
}
type State struct {
	ID            string  `json:"id"`
	Index         int     `json:"index"`
	Stage         string  `json:"stage"`
	Model         string  `json:"model"`
	TokenID       string  `json:"token_id,omitempty"`
	UpstreamJobID string  `json:"upstream_job_id,omitempty"`
	Progress      float64 `json:"progress"`
	Attempts      int     `json:"attempts"`
	CreatedAt     int64   `json:"created_at"`
	UpdatedAt     int64   `json:"updated_at"`
	Error         string  `json:"error,omitempty"`
	NextRunAt     int64   `json:"next_run_at,omitempty"`
}
type work struct {
	req        Request
	ctx        context.Context
	cancel     context.CancelFunc
	result     chan outcome
	state      *State
	lease      *store.Lease
	submission adobe.Submission
	excluded   map[string]bool
	pollErrors int
	finishOnce sync.Once
}
type outcome struct {
	result Result
	err    error
}
type pollItem struct {
	at  time.Time
	seq uint64
	job *work
}
type pollHeap []pollItem

func (h pollHeap) Len() int           { return len(h) }
func (h pollHeap) Less(i, j int) bool { return h[i].at.Before(h[j].at) }
func (h pollHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *pollHeap) Push(x any)        { *h = append(*h, x.(pollItem)) }
func (h *pollHeap) Pop() any          { old := *h; n := len(old); x := old[n-1]; *h = old[:n-1]; return x }

type Scheduler struct {
	cfg      func() appconfig.Config
	client   *adobe.Client
	tokens   *store.Pool
	metrics  *metrics.Registry
	schedule chan pollItem
	stop     chan struct{}
	drained  atomic.Bool
	seq      atomic.Uint64
	mu       sync.RWMutex
	states   map[string]*State
	cancels  map[string]context.CancelFunc
	wg       sync.WaitGroup
}

func New(cfg func() appconfig.Config, client *adobe.Client, tokens *store.Pool, m *metrics.Registry) *Scheduler {
	s := &Scheduler{cfg: cfg, client: client, tokens: tokens, metrics: m, schedule: make(chan pollItem), stop: make(chan struct{}), states: map[string]*State{}, cancels: map[string]context.CancelFunc{}}
	s.wg.Add(1)
	go s.timer()
	return s
}
func (s *Scheduler) Close() {
	close(s.stop)
	s.mu.Lock()
	for _, cancel := range s.cancels {
		cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}
func (s *Scheduler) SetDrain(v bool)       { s.drained.Store(v) }
func (s *Scheduler) Drained() bool         { return s.drained.Load() }
func stateKey(id string, index int) string { return fmt.Sprintf("%s:%d", id, index) }
func (s *Scheduler) Submit(ctx context.Context, req Request) (Result, error) {
	if s.drained.Load() {
		return Result{}, errors.New("service is draining")
	}
	cfg := s.cfg()
	if req.Delivery == "" {
		req.Delivery = cfg.ImageDeliveryMode
	}
	jobCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.GenerateTimeoutSeconds)*time.Second)
	w := &work{req: req, ctx: jobCtx, cancel: cancel, result: make(chan outcome, 1), excluded: map[string]bool{}, state: &State{ID: req.ID, Index: req.Index, Stage: "SUBMITTING", Model: req.Options.ModelID, CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}}
	key := stateKey(req.ID, req.Index)
	s.mu.Lock()
	cutoff := time.Now().Add(-60 * time.Second).Unix()
	for oldKey, state := range s.states {
		if (state.Stage == "COMPLETED" || state.Stage == "FAILED") && state.UpdatedAt < cutoff {
			delete(s.states, oldKey)
		}
	}
	s.states[key] = w.state
	s.cancels[key] = cancel
	s.mu.Unlock()
	s.metrics.Stage("submitting", 1)
	go s.runSubmit(w)
	out := <-w.result
	return out.result, out.err
}
func (s *Scheduler) setStage(w *work, stage string) {
	s.mu.Lock()
	old := w.state.Stage
	if old != stage {
		s.metrics.Stage(strings.ToLower(old), -1)
		s.metrics.Stage(strings.ToLower(stage), 1)
	}
	w.state.Stage = stage
	w.state.UpdatedAt = time.Now().Unix()
	s.mu.Unlock()
}
func (s *Scheduler) updateState(w *work, change func(*State)) {
	s.mu.Lock()
	change(w.state)
	w.state.UpdatedAt = time.Now().Unix()
	s.mu.Unlock()
}
func (s *Scheduler) finish(w *work, result Result, err error) {
	w.finishOnce.Do(func() {
		stage := "COMPLETED"
		if errors.Is(err, context.Canceled) {
			stage = "CANCELLED"
		} else if err != nil {
			stage = "FAILED"
		}
		s.setStage(w, stage)
		if err != nil {
			s.updateState(w, func(state *State) { state.Error = err.Error() })
		}
		if w.lease != nil {
			w.lease.Release()
			w.lease = nil
		}
		w.cancel()
		key := stateKey(w.req.ID, w.req.Index)
		s.mu.Lock()
		delete(s.cancels, key)
		s.mu.Unlock()
		w.result <- outcome{result: result, err: err}
	})
}
func (s *Scheduler) runSubmit(w *work) {
	s.setStage(w, "TOKEN_WAIT")
	cfg := s.cfg()
	lease, err := s.tokens.Acquire(w.ctx, w.excluded, cfg.TokenRotationStrategy)
	if err != nil {
		s.finish(w, Result{}, errors.New("no active token available"))
		return
	}
	w.lease = lease
	s.updateState(w, func(state *State) { state.TokenID = lease.Token.ID; state.Attempts++ })
	if w.req.DirectMask {
		s.runDirectMask(w)
		return
	}
	s.setStage(w, "UPLOADING")
	ids := make([]string, 0, len(w.req.Sources))
	for _, source := range w.req.Sources {
		f, e := os.Open(source.Path)
		if e != nil {
			err = e
			break
		}
		id, e := s.client.Upload(w.ctx, lease.Token.Value, source.MIME, f, source.Size)
		f.Close()
		if e != nil {
			err = e
			break
		}
		ids = append(ids, id)
	}
	if err == nil {
		s.setStage(w, "SUBMITTING")
		opt := w.req.Options
		opt.SourceImageIDs = ids
		start := time.Now()
		w.submission, err = s.client.Submit(w.ctx, lease.Token.Value, opt)
		s.metrics.Observe("submit", time.Since(start))
	}
	if err != nil {
		s.handleSubmitError(w, err)
		return
	}
	s.updateState(w, func(state *State) { state.UpstreamJobID = w.submission.JobID; state.Progress = 0 })
	s.setStage(w, "WAITING_POLL")
	s.schedulePoll(w, time.Duration(cfg.PollIntervalSeconds)*time.Second)
}

func (s *Scheduler) runDirectMask(w *work) {
	if len(w.req.Sources) == 0 {
		s.finish(w, Result{}, errors.New("clarity-free requires an input image"))
		return
	}
	s.setStage(w, "MASKING")
	source := w.req.Sources[0]
	f, err := os.Open(source.Path)
	if err != nil {
		s.finish(w, Result{}, err)
		return
	}
	id, err := s.client.Upload(w.ctx, w.lease.Token.Value, source.MIME, f, source.Size)
	f.Close()
	if err != nil {
		s.handleSubmitError(w, err)
		return
	}
	maskURL, err := s.client.SelectSubject(w.ctx, w.lease.Token.Value, id)
	if err != nil {
		s.handleSubmitError(w, err)
		return
	}
	original, err := os.ReadFile(source.Path)
	if err != nil {
		s.finish(w, Result{}, err)
		return
	}
	processed, err := s.applyMask(w, original, maskURL)
	if err != nil {
		s.finish(w, Result{}, err)
		return
	}
	s.finishBytes(w, processed)
}
func (s *Scheduler) handleSubmitError(w *work, err error) {
	kind := adobe.KindOf(err)
	id := w.lease.Token.ID
	switch kind {
	case adobe.KindAuth:
		s.tokens.MarkInvalid(id, err.Error())
		w.excluded[id] = true
	case adobe.KindQuota:
		s.tokens.MarkExhausted(id, err.Error())
		w.excluded[id] = true
	case adobe.KindRateLimit:
		s.metrics.RateLimit()
		s.tokens.Cooldown(id, time.Duration(s.cfg().RateLimitCooldownSeconds)*time.Second, err.Error())
	case adobe.KindTemporary:
		s.tokens.Cooldown(id, 5*time.Second, err.Error())
	default:
		s.finish(w, Result{}, err)
		return
	}
	w.lease.Release()
	w.lease = nil
	cfg := s.cfg()
	if !cfg.RetryEnabled || w.state.Attempts >= cfg.RetryMaxAttempts {
		s.finish(w, Result{}, err)
		return
	}
	s.metrics.Retry()
	s.setStage(w, "RETRY_WAIT")
	multiplier := 1 << uint(max(w.state.Attempts-1, 0))
	delay := time.Duration(float64(time.Second) * cfg.RetryBackoffSeconds * float64(multiplier))
	time.AfterFunc(delay, func() {
		select {
		case <-w.ctx.Done():
			s.finish(w, Result{}, w.ctx.Err())
		case <-s.stop:
			s.finish(w, Result{}, errors.New("scheduler stopped"))
		default:
			go s.runSubmit(w)
		}
	})
}

func (s *Scheduler) schedulePoll(w *work, delay time.Duration) {
	at := time.Now().Add(delay)
	s.updateState(w, func(state *State) { state.NextRunAt = at.Unix() })
	item := pollItem{at: at, seq: s.seq.Add(1), job: w}
	select {
	case s.schedule <- item:
	case <-w.ctx.Done():
		s.finish(w, Result{}, w.ctx.Err())
	}
}
func (s *Scheduler) timer() {
	defer s.wg.Done()
	h := &pollHeap{}
	heap.Init(h)
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	for {
		var timerC <-chan time.Time
		if h.Len() > 0 {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			d := time.Until((*h)[0].at)
			if d < 0 {
				d = 0
			}
			timer.Reset(d)
			timerC = timer.C
		}
		select {
		case <-s.stop:
			return
		case item := <-s.schedule:
			heap.Push(h, item)
		case <-timerC:
			for h.Len() > 0 && !time.Now().Before((*h)[0].at) {
				item := heap.Pop(h).(pollItem)
				select {
				case <-item.job.ctx.Done():
					s.finish(item.job, Result{}, item.job.ctx.Err())
				default:
					go s.runPoll(item.job)
				}
			}
		}
	}
}
func (s *Scheduler) runPoll(w *work) {
	s.setStage(w, "POLLING")
	start := time.Now()
	result, err := s.client.Poll(w.ctx, w.lease.Token.Value, w.submission)
	s.metrics.Observe("poll", time.Since(start))
	if err != nil {
		kind := adobe.KindOf(err)
		if s.cfg().RetryEnabled && (kind == adobe.KindTemporary || kind == adobe.KindRateLimit) && w.pollErrors < s.cfg().RetryMaxAttempts {
			w.pollErrors++
			s.metrics.Retry()
			s.setStage(w, "WAITING_POLL")
			s.schedulePoll(w, time.Duration(w.pollErrors*3)*time.Second)
			return
		}
		s.finish(w, Result{}, err)
		return
	}
	w.pollErrors = 0
	s.updateState(w, func(state *State) { state.Progress = result.Progress })
	if !result.Completed {
		s.setStage(w, "WAITING_POLL")
		s.schedulePoll(w, result.RetryAfter)
		return
	}
	s.tokens.MarkSuccess(w.lease.Token.ID)
	if w.req.Delivery == "remote_url" && !w.req.Transparent {
		s.metrics.Output()
		s.finish(w, Result{URL: result.ImageURL, JobID: w.submission.JobID, TokenID: w.lease.Token.ID}, nil)
		return
	}
	s.updateState(w, func(state *State) { state.Error = result.ImageURL })
	s.setStage(w, "DOWNLOADING")
	go s.runDownload(w)
}
func (s *Scheduler) runDownload(w *work) {
	s.setStage(w, "DOWNLOADING")
	s.mu.Lock()
	imageURL := w.state.Error
	w.state.Error = ""
	s.mu.Unlock()
	start := time.Now()
	if w.req.Transparent {
		original, err := s.downloadBytes(w.ctx, imageURL)
		if err != nil {
			s.finish(w, Result{}, err)
			return
		}
		imageID, err := s.client.Upload(w.ctx, w.lease.Token.Value, "image/png", bytes.NewReader(original), int64(len(original)))
		if err != nil {
			s.finish(w, Result{}, err)
			return
		}
		maskURL, err := s.client.SelectSubject(w.ctx, w.lease.Token.Value, imageID)
		if err != nil {
			s.finish(w, Result{}, err)
			return
		}
		processed, err := s.applyMask(w, original, maskURL)
		if err != nil {
			s.finish(w, Result{}, err)
			return
		}
		s.metrics.Observe("download", time.Since(start))
		s.finishBytes(w, processed)
		return
	}
	if w.req.Delivery == "b64_json" {
		data, err := s.downloadBytes(w.ctx, imageURL)
		s.metrics.Observe("download", time.Since(start))
		if err != nil {
			s.finish(w, Result{}, err)
			return
		}
		s.metrics.Output()
		s.finish(w, Result{Bytes: data, JobID: w.submission.JobID, TokenID: w.lease.Token.ID}, nil)
		return
	}
	cfg := s.cfg()
	dir := w.req.GeneratedDir
	if dir == "" {
		dir = filepath.Join("data", "generated")
	}
	_ = os.MkdirAll(dir, 0750)
	name := fmt.Sprintf("%s-%d.png", w.req.ID, w.req.Index)
	final := filepath.Join(dir, name)
	part := final + ".part"
	err := s.downloadFile(w.ctx, imageURL, part)
	if err == nil {
		err = os.Rename(part, final)
	} else {
		_ = os.Remove(part)
	}
	s.metrics.Observe("download", time.Since(start))
	if err != nil {
		s.finish(w, Result{}, err)
		return
	}
	base := strings.TrimRight(w.req.PublicBaseURL, "/")
	if base == "" {
		base = strings.TrimRight(cfg.PublicBaseURL, "/")
	}
	s.metrics.Output()
	s.finish(w, Result{URL: base + "/generated/" + name, JobID: w.submission.JobID, TokenID: w.lease.Token.ID}, nil)
}

func (s *Scheduler) downloadBytes(ctx context.Context, imageURL string) ([]byte, error) {
	attempts := max(s.cfg().DownloadAttempts, 1)
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		var buffer bytes.Buffer
		writer := &limitedWriter{w: &buffer, remaining: s.cfg().MemoryBudgetMB << 20}
		if _, err := s.client.Download(ctx, imageURL, writer); err == nil {
			return buffer.Bytes(), nil
		} else {
			lastErr = err
		}
		if attempt < attempts && !sleepContext(ctx, time.Duration(attempt)*time.Second) {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func (s *Scheduler) downloadFile(ctx context.Context, imageURL, target string) error {
	attempts := max(s.cfg().DownloadAttempts, 1)
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		file, err := os.Create(target)
		if err == nil {
			_, err = s.client.Download(ctx, imageURL, file)
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
		}
		if err == nil {
			return nil
		}
		lastErr = err
		_ = os.Remove(target)
		if attempt < attempts && !sleepContext(ctx, time.Duration(attempt)*time.Second) {
			return ctx.Err()
		}
	}
	return lastErr
}

func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

type limitedWriter struct {
	w         io.Writer
	remaining int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("download exceeds image memory budget")
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	return n, err
}
func (s *Scheduler) applyMask(w *work, original []byte, maskURL string) ([]byte, error) {
	mask, err := s.downloadBytes(w.ctx, maskURL)
	if err != nil {
		return nil, err
	}
	return applyAlpha(original, mask)
}
func applyAlpha(original, maskBytes []byte) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(original))
	if err != nil {
		return nil, err
	}
	mask, _, err := image.Decode(bytes.NewReader(maskBytes))
	if err != nil {
		return nil, err
	}
	bounds, maskBounds := src.Bounds(), mask.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	for y := 0; y < bounds.Dy(); y++ {
		for x := 0; x < bounds.Dx(); x++ {
			c := color.NRGBAModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			mx, my := maskBounds.Min.X+x*maskBounds.Dx()/bounds.Dx(), maskBounds.Min.Y+y*maskBounds.Dy()/bounds.Dy()
			mr, mg, mb, _ := mask.At(mx, my).RGBA()
			gray := uint8(((mr + mg + mb) / 3) >> 8)
			c.A = uint8(uint16(c.A) * uint16(gray) / 255)
			out.SetNRGBA(x, y, c)
		}
	}
	var encoded bytes.Buffer
	if err = png.Encode(&encoded, out); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}
func (s *Scheduler) finishBytes(w *work, data []byte) {
	if w.req.Delivery == "b64_json" {
		s.metrics.Output()
		s.finish(w, Result{Bytes: data, JobID: w.submission.JobID, TokenID: w.lease.Token.ID}, nil)
		return
	}
	dir := w.req.GeneratedDir
	if dir == "" {
		dir = filepath.Join("data", "generated")
	}
	_ = os.MkdirAll(dir, 0750)
	name := fmt.Sprintf("%s-%d.png", w.req.ID, w.req.Index)
	final := filepath.Join(dir, name)
	if err := os.WriteFile(final, data, 0640); err != nil {
		s.finish(w, Result{}, err)
		return
	}
	base := strings.TrimRight(w.req.PublicBaseURL, "/")
	s.metrics.Output()
	s.finish(w, Result{URL: base + "/generated/" + name, JobID: w.submission.JobID, TokenID: w.lease.Token.ID}, nil)
}
func (s *Scheduler) Cancel(id string) int {
	s.mu.RLock()
	cancels := []context.CancelFunc{}
	for key, cancel := range s.cancels {
		if strings.HasPrefix(key, id+":") {
			cancels = append(cancels, cancel)
		}
	}
	s.mu.RUnlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}
func (s *Scheduler) Snapshot(limit int) map[string]any {
	s.mu.RLock()
	items := make([]State, 0, len(s.states))
	for _, state := range s.states {
		items = append(items, *state)
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return items[i].UpdatedAt > items[j].UpdatedAt })
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	counts := map[string]int{}
	for _, item := range items {
		counts[strings.ToLower(item.Stage)]++
	}
	return map[string]any{"summary": counts, "items": items, "draining": s.drained.Load(), "concurrency_mode": "external"}
}
func CopyFile(dst string, src io.Reader) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0750); err != nil {
		return 0, err
	}
	part := dst + ".part"
	f, err := os.Create(part)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, src)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(part, dst)
	} else {
		_ = os.Remove(part)
	}
	return n, err
}
