package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adobe2api/adobe2api-go/internal/adobe"
	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
	"github.com/adobe2api/adobe2api-go/internal/scheduler"
	"github.com/adobe2api/adobe2api-go/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

//go:embed web
var webFiles embed.FS

type Server struct {
	cfg          *appconfig.Manager
	tokens       *store.Pool
	profiles     *store.Profiles
	refresher    *store.Refresher
	logs         *store.LogStore
	tasks        *store.Tasks
	scheduler    *scheduler.Scheduler
	adobe        *adobe.Client
	metrics      *metrics.Registry
	memoryLimit  int64
	requestSeq   atomic.Uint64
	started      time.Time
	tempDir      string
	generatedDir string
	mu           sync.Mutex
	entities     map[string]map[string]any
}

func New(cfg *appconfig.Manager, tokens *store.Pool, profiles *store.Profiles, refresher *store.Refresher, logs *store.LogStore, tasks *store.Tasks, sched *scheduler.Scheduler, client *adobe.Client, m *metrics.Registry) *Server {
	c := cfg.Get()
	tempDir := filepath.Join("data", "tmp")
	generatedDir := filepath.Join("data", "generated")
	_ = os.MkdirAll(tempDir, 0750)
	_ = os.MkdirAll(generatedDir, 0750)
	return &Server{cfg: cfg, tokens: tokens, profiles: profiles, refresher: refresher, logs: logs, tasks: tasks, scheduler: sched, adobe: client, metrics: m, memoryLimit: c.MemoryBudgetMB << 20, started: time.Now(), tempDir: tempDir, generatedDir: generatedDir, entities: map[string]map[string]any{}}
}
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer, s.requestLogger)
	r.Get("/healthz", s.health)
	r.Get("/readyz", s.ready)
	r.Get("/metrics", s.prometheus)
	r.Handle("/generated/*", s.generatedFiles())
	r.Get("/", s.adminPage)
	r.Get("/login", s.loginPage)
	r.Get("/admin.css", func(w http.ResponseWriter, r *http.Request) { s.serveWeb(w, "admin.css") })
	r.Get("/admin.js", func(w http.ResponseWriter, r *http.Request) { s.serveWeb(w, "admin.js") })
	r.Handle("/assets/*", s.webAssets())
	r.Post("/api/v1/auth/login", s.login)
	r.Get("/api/v1/auth/me", s.me)
	r.Post("/api/v1/auth/logout", s.logout)
	r.Route("/v1", func(r chi.Router) {
		r.Use(s.serviceAuth)
		r.Get("/models", s.listModels)
		r.Post("/images/generations", s.imagesGenerations)
		r.Post("/images/edits", s.imagesEdits)
		r.Post("/chat/completions", s.chat)
		r.Post("/entities", s.createEntity)
		r.Get("/entities", s.listEntities)
		r.Delete("/entities/*", s.deleteEntity)
	})
	r.With(s.serviceAuth).Get("/v1beta/models", s.geminiModels)
	r.With(s.serviceAuth).Get("/v1beta/models/{model}", s.geminiModel)
	r.Post("/v1beta/models/{model}:generateContent", s.geminiGenerate)
	r.Post("/v1beta/models/{model}:streamGenerateContent", s.geminiStream)
	r.With(s.serviceAuth).Post("/api/v1/generate", s.nativeGenerate)
	r.With(s.serviceAuth).Get("/api/v1/generate/{id}", s.nativeTask)
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(s.adminAuth)
		r.Get("/tokens", s.tokensList)
		r.Post("/tokens", s.tokenAdd)
		r.Post("/tokens/batch", s.tokenAdd)
		r.Post("/tokens/export", s.tokenExport)
		r.Post("/tokens/delete-batch", s.tokenDeleteBatch)
		r.Post("/tokens/credits/refresh-batch", s.tokenCreditsBatch)
		r.Delete("/tokens/{id}", s.tokenDelete)
		r.Put("/tokens/{id}/status", s.tokenStatus)
		r.Post("/tokens/{id}/refresh", s.tokenRefresh)
		r.Put("/tokens/{id}/auto-refresh", s.tokenAutoRefresh)
		r.Post("/tokens/{id}/credits/refresh", s.tokenCredits)
		r.Get("/refresh-profiles", s.profilesList)
		r.Post("/refresh-profiles/import-cookie", s.profileImport)
		r.Post("/refresh-profiles/import-cookie-batch", s.profileImportBatch)
		r.Post("/refresh-profiles/export-cookies", s.profileExport)
		r.Post("/refresh-profiles/refresh-batch", s.profileRefreshBatch)
		r.Post("/refresh-profiles/delete-batch", s.profileDeleteBatch)
		r.Put("/refresh-profiles/enabled-batch", s.profileEnabledBatch)
		r.Post("/refresh-profiles/{id}/refresh-now", s.profileRefresh)
		r.Put("/refresh-profiles/{id}/enabled", s.profileEnabled)
		r.Delete("/refresh-profiles/{id}", s.profileDelete)
		r.Get("/config", s.configGet)
		r.Put("/config", s.configPut)
		r.Post("/config/proxy-test", s.proxyTest)
		r.Get("/logs", s.logsList)
		r.Delete("/logs", s.logsClear)
		r.Get("/logs/stats", s.logsStats)
		r.Get("/logs/running", s.logsRunning)
		r.Get("/logs/errors/{code}", s.logDetail)
		r.Get("/image-queue", s.queue)
		r.Post("/runtime/drain", s.drain)
		r.Post("/runtime/resume", s.resume)
		r.Post("/runtime/cancel/{id}", s.cancel)
		r.Post("/runtime/token-cooldowns/clear", s.clearCooldown)
		r.Post("/runtime/storage/prune", s.prune)
	})
	r.Route("/api/v1/ops", func(r chi.Router) {
		r.Use(s.opsAuth)
		r.Get("/snapshot", s.opsSnapshot)
		r.Get("/accounts", s.opsAccounts)
		r.Get("/logs", s.opsLogs)
	})
	return r
}
func (s *Server) generatedFiles() http.Handler {
	handler := http.StripPrefix("/generated/", http.FileServer(http.Dir(s.generatedDir)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
		handler.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status    int
	bytes     int64
	errorBody bytes.Buffer
}

func (w *statusWriter) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }
func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	if w.status >= 400 && w.errorBody.Len() < 4096 {
		_, _ = w.errorBody.Write(b[:min(len(b), 4096-w.errorBody.Len())])
	}
	return n, err
}

type requestLogContext struct {
	Model, Prompt, RequestType, RequestParams, PreviewURL, PreviewKind, TokenID string
}
type requestLogContextKey struct{}

func logContext(r *http.Request) *requestLogContext {
	value, _ := r.Context().Value(requestLogContextKey{}).(*requestLogContext)
	return value
}
func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		meta := &requestLogContext{}
		r = r.WithContext(context.WithValue(r.Context(), requestLogContextKey{}, meta))
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = 200
		}
		failed := sw.status >= 400
		s.metrics.Request(failed)
		s.metrics.BytesOut(sw.bytes)
		if shouldLogRequest(r) {
			promptPreview := meta.Prompt
			if len(promptPreview) > 180 {
				promptPreview = promptPreview[:180]
			}
			errorText := ""
			if sw.status >= 400 {
				errorText = strings.TrimSpace(sw.errorBody.String())
			}
			s.logs.Add(store.LogRecord{ID: s.requestID(), TS: float64(time.Now().UnixNano()) / 1e9, Method: r.Method, Path: r.URL.Path, StatusCode: sw.status, DurationMS: time.Since(start).Milliseconds(), Operation: strings.Trim(r.URL.Path, "/"), Model: meta.Model, Prompt: meta.Prompt, PromptPreview: promptPreview, RequestType: meta.RequestType, RequestParams: meta.RequestParams, PreviewURL: meta.PreviewURL, PreviewKind: meta.PreviewKind, Error: errorText, TokenID: meta.TokenID})
		}
	})
}

func shouldLogRequest(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/assets/") || strings.HasPrefix(r.URL.Path, "/generated/") {
		return false
	}
	for _, prefix := range []string{
		"/api/v1/auth/", "/api/v1/tokens", "/api/v1/refresh-profiles",
		"/api/v1/config", "/api/v1/logs", "/api/v1/image-queue",
		"/api/v1/runtime/", "/api/v1/ops/",
	} {
		if strings.HasPrefix(r.URL.Path, prefix) {
			return false
		}
	}
	if r.Method != http.MethodGet {
		return true
	}
	switch r.URL.Path {
	case "/", "/login", "/healthz", "/readyz", "/metrics", "/admin.css", "/admin.js",
		"/api/v1/tokens", "/api/v1/refresh-profiles", "/api/v1/config", "/api/v1/logs",
		"/api/v1/logs/stats", "/api/v1/image-queue", "/api/v1/auth/me":
		return false
	default:
		return true
	}
}
func (s *Server) requestID() string {
	return fmt.Sprintf("%x-%x", time.Now().UnixMilli(), s.requestSeq.Add(1))
}
func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func readJSON(w http.ResponseWriter, r *http.Request, max int64, out any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	d := json.NewDecoder(r.Body)
	d.UseNumber()
	if err := d.Decode(out); err != nil {
		writeJSONDecodeError(w, err)
		return false
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("request body must contain a single JSON value")
		}
		writeJSONDecodeError(w, err)
		return false
	}
	return true
}

func writeJSONDecodeError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		status = http.StatusRequestEntityTooLarge
	}
	jsonResponse(w, status, map[string]any{"error": map[string]any{"message": "invalid JSON request: " + err.Error(), "type": "invalid_request_error"}})
}

func accessKey(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	for _, value := range []string{r.Header.Get("X-API-Key"), r.Header.Get("X-Goog-API-Key"), r.URL.Query().Get("key")} {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
func (s *Server) serviceAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := accessKey(r)
		expected := s.cfg.Get().APIKey
		if expected != "" && !hmac.Equal([]byte(key), []byte(expected)) {
			jsonResponse(w, 401, map[string]any{"error": map[string]any{"message": "Invalid API key", "type": "authentication_error"}})
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (s *Server) sessionValue() string {
	cfg := s.cfg.Get()
	sum := hmac.New(sha256.New, []byte(cfg.AdminSessionSecret))
	sum.Write([]byte(cfg.AdminUsername + ":" + cfg.AdminPassword))
	return hex.EncodeToString(sum.Sum(nil))
}
func (s *Server) isAdmin(r *http.Request) bool {
	c, err := r.Cookie("adobe2api_session")
	return err == nil && hmac.Equal([]byte(c.Value), []byte(s.sessionValue()))
}
func (s *Server) adminAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			jsonResponse(w, 401, map[string]string{"detail": "Unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (s *Server) opsAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := s.cfg.Get().OpsKey
		if key == "" || !hmac.Equal([]byte(r.Header.Get("X-Adobe2API-Ops-Key")), []byte(key)) {
			jsonResponse(w, 404, map[string]string{"detail": "Not Found"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (s *Server) publicBase(r *http.Request) string {
	if v := strings.TrimSpace(s.cfg.Get().PublicBaseURL); v != "" {
		return strings.TrimRight(v, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
