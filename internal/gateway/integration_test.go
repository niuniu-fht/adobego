package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/adobe2api/adobe2api-go/internal/adobe"
	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
	"github.com/adobe2api/adobe2api-go/internal/scheduler"
	"github.com/adobe2api/adobe2api-go/internal/store"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testServer(t *testing.T, upstream string) (*Server, func()) {
	t.Helper()
	root := t.TempDir()
	cfg := appconfig.Default()
	cfg.UseProxy = false
	cfg.APIKey = "test-key"
	cfg.AdminSessionSecret = "secret"
	cfg.AdobeSubmitURL = upstream + "/submit"
	cfg.AdobeUploadURL = upstream + "/upload"
	cfg.PollIntervalSeconds = 1
	cfg.GenerateTimeoutSeconds = 10
	cfg.PublicBaseURL = "http://gateway"
	manager, err := appconfig.Open(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = manager.Save(cfg); err != nil {
		t.Fatal(err)
	}
	tokens, err := store.OpenTokenPool(filepath.Join(root, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	tokens.Add("token-a", "token-b")
	profiles, _ := store.OpenProfiles(filepath.Join(root, "profiles.json"))
	refresher := store.NewRefresher(profiles, tokens, func() time.Duration { return time.Hour })
	m := metrics.New()
	logs, err := store.OpenLogStore(filepath.Join(root, "logs.jsonl"), 100, 100, m)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := adobe.NewClient(manager.Get, m)
	sched := scheduler.New(manager.Get, client, tokens, m)
	server := New(manager, tokens, profiles, refresher, logs, store.NewTasks(100), sched, client, m)
	server.tempDir = filepath.Join(root, "tmp")
	server.generatedDir = filepath.Join(root, "generated")
	return server, func() { sched.Close(); logs.Close() }
}
func TestOpenAIRemoteURL(t *testing.T) {
	var polls atomic.Int32
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/submit":
			var p map[string]any
			json.NewDecoder(r.Body).Decode(&p)
			if p["prompt"] != "draw" {
				t.Errorf("payload=%v", p)
			}
			json.NewEncoder(w).Encode(map[string]any{"links": map[string]string{"result": ts.URL + "/poll/job-1"}})
		case "/poll/job-1":
			if polls.Add(1) < 2 {
				json.NewEncoder(w).Encode(map[string]any{"status": "RUNNING"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"outputs": []any{map[string]any{"image": map[string]string{"presignedUrl": ts.URL + "/image.png"}}}})
		case "/image.png":
			io.WriteString(w, "png")
		}
	}))
	defer ts.Close()
	s, close := testServer(t, ts.URL)
	defer close()
	body := strings.NewReader(`{"model":"gpt-image-2","prompt":"draw","response_format":"url"}`)
	req := httptest.NewRequest("POST", "/v1/images/generations", body)
	req.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), ts.URL+"/image.png") {
		t.Fatal(w.Body.String())
	}
	time.Sleep(350 * time.Millisecond)
	rows, total := s.logs.List(20, 1, "draw", false)
	if total != 1 || len(rows) != 1 {
		t.Fatalf("generation log total=%d rows=%+v", total, rows)
	}
	if rows[0].Model != "gpt-image-2" || rows[0].Prompt != "draw" || rows[0].PreviewURL != ts.URL+"/image.png" || rows[0].TokenID == "" {
		t.Fatalf("generation log missing context: %+v", rows[0])
	}
	if !strings.Contains(rows[0].RequestParams, `"n":1`) || !strings.Contains(rows[0].RequestParams, `"size":"auto"`) || !strings.Contains(rows[0].RequestParams, `"aspect_ratio":"auto"`) || !strings.Contains(rows[0].RequestParams, `"output_resolution":"auto"`) || !strings.Contains(rows[0].RequestParams, `"response_format":"url"`) {
		t.Fatalf("generation log has raw rather than effective params: %s", rows[0].RequestParams)
	}
}
func TestOpenAIBase64Downloads(t *testing.T) {
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/submit":
			json.NewEncoder(w).Encode(map[string]any{"links": map[string]string{"result": ts.URL + "/poll/1"}})
		case strings.HasPrefix(r.URL.Path, "/poll"):
			json.NewEncoder(w).Encode(map[string]any{"outputs": []any{map[string]any{"image": map[string]string{"presignedUrl": ts.URL + "/img"}}}})
		case r.URL.Path == "/img":
			io.WriteString(w, "image-bytes")
		}
	}))
	defer ts.Close()
	s, close := testServer(t, ts.URL)
	defer close()
	req := httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2","prompt":"draw","response_format":"b64_json"}`))
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "aW1hZ2UtYnl0ZXM=") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestGeminiModelListRequiresCompatibleAPIKey(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()

	unauthorized := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, unauthorized)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d body=%s", w.Code, w.Body.String())
	}

	authorized := httptest.NewRequest(http.MethodGet, "/v1beta/models?key=test-key", nil)
	w = httptest.NewRecorder()
	s.Router().ServeHTTP(w, authorized)
	if w.Code != http.StatusOK {
		t.Fatalf("authorized status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestImageEditsAcceptsImagesAliasAndRejectsFakeImage(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()

	var body strings.Builder
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("images", "fake.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(part, "not an image")
	_ = writer.WriteField("prompt", "edit")
	_ = writer.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(body.String()))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported image MIME type") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestAllOutputsSubmitImmediatelyWithoutInternalConcurrencyLimit(t *testing.T) {
	const outputs = 10
	var submitted atomic.Int32
	allSubmitted := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/submit":
			current := submitted.Add(1)
			if current == outputs && once.CompareAndSwap(false, true) {
				close(allSubmitted)
			}
			<-release
			json.NewEncoder(w).Encode(map[string]any{"links": map[string]string{"result": ts.URL + "/poll/" + fmt.Sprint(current)}})
		case strings.HasPrefix(r.URL.Path, "/poll/"):
			json.NewEncoder(w).Encode(map[string]any{"outputs": []any{map[string]any{"image": map[string]string{"presignedUrl": ts.URL + "/image.png"}}}})
		}
	}))
	defer ts.Close()
	s, closeServer := testServer(t, ts.URL)
	defer closeServer()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2","prompt":"parallel","n":10,"response_format":"url"}`))
		req.Header.Set("Authorization", "Bearer test-key")
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, req)
		done <- w
	}()
	select {
	case <-allSubmitted:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatalf("only %d/%d outputs reached Adobe submit; an internal limit is blocking work", submitted.Load(), outputs)
	}
	close(release)
	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("generation did not finish")
	}
}

func TestNativeTaskUsesCancellableSchedulerID(t *testing.T) {
	submitted := make(chan struct{})
	release := make(chan struct{})
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/submit" {
			close(submitted)
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{"links": map[string]string{"result": upstream.URL + "/poll"}})
		}
	}))
	defer upstream.Close()
	s, closeServer := testServer(t, upstream.URL)
	defer closeServer()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/generate", strings.NewReader(`{"model":"gpt-image-2","prompt":"cancel me"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.TaskID == "" {
		t.Fatalf("response=%+v err=%v", response, err)
	}
	select {
	case <-submitted:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("native task did not submit")
	}
	if cancelled := s.scheduler.Cancel(response.TaskID); cancelled != 1 {
		close(release)
		t.Fatalf("cancelled=%d for task_id=%s", cancelled, response.TaskID)
	}
	close(release)
}

var _ = context.Background
var _ = fmt.Sprint
var _ = time.Now
