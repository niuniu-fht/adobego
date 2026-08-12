package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/scheduler"
	"github.com/go-chi/chi/v5"
)

type idSelection struct {
	IDs []string `json:"ids"`
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, 200, map[string]any{"status": "ok", "uptime_seconds": int64(time.Since(s.started).Seconds())})
}
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	reasons := []string{}
	if s.scheduler.Drained() {
		reasons = append(reasons, "draining")
	}
	if s.tokens.Available() == 0 {
		reasons = append(reasons, "no active tokens")
	}
	if _, err := os.Stat(s.cfg.Path()); err != nil {
		reasons = append(reasons, "config unreadable")
	}
	cfg := s.cfg.Get()
	if cfg.AdminUsername == "admin" && cfg.AdminPassword == "admin" || cfg.AdminSessionSecret == "change-me" || cfg.AdminSessionSecret == "change-this-session-secret" {
		reasons = append(reasons, "insecure admin credentials")
	}
	if _, bytes := generatedStorageUsage(); cfg.GeneratedMaxSizeMB > 0 && bytes >= cfg.GeneratedMaxSizeMB<<20 {
		reasons = append(reasons, "generated storage full")
	}
	status := 200
	if len(reasons) > 0 {
		status = 503
	}
	jsonResponse(w, status, map[string]any{"ready": status == 200, "reasons": reasons})
}
func (s *Server) prometheus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	s.metrics.Prometheus(w)
}
func (s *Server) serveWeb(w http.ResponseWriter, name string) {
	sub, _ := fs.Sub(webFiles, "web")
	data, err := fs.ReadFile(sub, name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	if strings.HasSuffix(name, ".html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	} else if strings.HasSuffix(name, ".css") {
		w.Header().Set("Content-Type", "text/css")
	} else {
		w.Header().Set("Content-Type", "application/javascript")
	}
	w.Write(data)
}
func (s *Server) webAssets() http.Handler {
	sub, _ := fs.Sub(webFiles, "web/vendor")
	return http.StripPrefix("/assets/", http.FileServer(http.FS(sub)))
}
func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(r) {
		http.Redirect(w, r, "/login", 302)
		return
	}
	s.serveWeb(w, "admin.html")
}
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) { s.serveWeb(w, "login.html") }
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, 1<<20, &body) {
		return
	}
	cfg := s.cfg.Get()
	if body.Username != cfg.AdminUsername || body.Password != cfg.AdminPassword {
		jsonResponse(w, 401, map[string]string{"detail": "Invalid username or password"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "adobe2api_session", Value: s.sessionValue(), Path: "/", HttpOnly: true, Secure: requestIsHTTPS(r, cfg), SameSite: http.SameSiteLaxMode, MaxAge: 86400})
	jsonResponse(w, 200, map[string]string{"status": "ok", "username": body.Username})
}

func requestIsHTTPS(r *http.Request, cfg appconfig.Config) bool {
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.PublicBaseURL)), "https://")
}
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(r) {
		jsonResponse(w, 401, map[string]string{"detail": "Unauthorized"})
		return
	}
	jsonResponse(w, 200, map[string]any{"authenticated": true, "username": s.cfg.Get().AdminUsername})
}
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "adobe2api_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func (s *Server) tokensList(w http.ResponseWriter, r *http.Request) {
	items := s.tokens.List()
	for _, item := range items {
		if value, _ := item["value"].(string); value != "" {
			item["expires_at"] = jwtNumericClaim(value, "exp")
		}
		profileID, _ := item["refresh_profile_id"].(string)
		if profileID == "" {
			item["auto_refresh_enabled"] = nil
			continue
		}
		if profile, ok := s.profiles.Get(profileID); ok {
			item["auto_refresh_enabled"] = profile.Enabled
		} else {
			item["auto_refresh_enabled"] = false
		}
	}
	jsonResponse(w, 200, map[string]any{"tokens": items, "summary": s.tokens.Summary()})
}
func (s *Server) tokenAdd(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, 8<<20, &body) {
		return
	}
	values := []string{}
	if v, ok := body["token"].(string); ok {
		values = append(values, v)
	}
	if rows, ok := body["tokens"].([]any); ok {
		for _, row := range rows {
			if v, ok := row.(string); ok {
				values = append(values, v)
			}
		}
	}
	n, err := s.tokens.Add(values...)
	if err != nil {
		jsonResponse(w, 500, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "added_count": n})
}
func (s *Server) tokenExport(w http.ResponseWriter, r *http.Request) {
	var body idSelection
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	items := s.tokens.Export(body.IDs)
	jsonResponse(w, 200, map[string]any{"status": "ok", "total": len(items), "selected": len(body.IDs) > 0, "tokens": items})
}
func (s *Server) tokenDeleteBatch(w http.ResponseWriter, r *http.Request) {
	var body idSelection
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	if len(body.IDs) == 0 {
		jsonResponse(w, 400, map[string]string{"detail": "ids is required"})
		return
	}
	deleted := []string{}
	missing := []string{}
	for _, id := range body.IDs {
		if s.removeTokenAndProfile(id) {
			deleted = append(deleted, id)
		} else {
			missing = append(missing, id)
		}
	}
	jsonResponse(w, 200, map[string]any{"status": map[bool]string{true: "partial", false: "ok"}[len(missing) > 0], "deleted_count": len(deleted), "missing_count": len(missing), "deleted_ids": deleted, "missing_ids": missing})
}
func (s *Server) tokenRefresh(w http.ResponseWriter, r *http.Request) {
	token, ok := s.tokens.Get(chi.URLParam(r, "id"))
	if !ok {
		jsonResponse(w, 404, map[string]string{"detail": "token not found"})
		return
	}
	if token.RefreshProfileID == "" {
		jsonResponse(w, 400, map[string]string{"detail": "this token is not bound to an auto refresh profile"})
		return
	}
	refreshed, err := s.refresher.Refresh(r.Context(), token.RefreshProfileID)
	if err != nil {
		jsonResponse(w, 502, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "token_id": refreshed.ID})
}
func (s *Server) tokenAutoRefresh(w http.ResponseWriter, r *http.Request) {
	token, ok := s.tokens.Get(chi.URLParam(r, "id"))
	if !ok {
		jsonResponse(w, 404, map[string]string{"detail": "token not found"})
		return
	}
	if token.RefreshProfileID == "" {
		jsonResponse(w, 400, map[string]string{"detail": "this token is not bound to an auto refresh profile"})
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if r.URL.Query().Has("enabled") {
		body.Enabled, _ = strconv.ParseBool(r.URL.Query().Get("enabled"))
	} else if !readJSON(w, r, 1<<20, &body) {
		return
	}
	if err := s.profiles.SetEnabled(token.RefreshProfileID, body.Enabled); err != nil {
		jsonResponse(w, 404, map[string]string{"detail": "refresh profile not found"})
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "enabled": body.Enabled})
}
func accountIDFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var data map[string]any
	if json.Unmarshal(payload, &data) != nil {
		return ""
	}
	for _, key := range []string{"user_id", "aa_id", "sub"} {
		if value, ok := data[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func jwtNumericClaim(token, claim string) int64 {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0
	}
	var data map[string]any
	if json.Unmarshal(payload, &data) != nil {
		return 0
	}
	switch value := data[claim].(type) {
	case float64:
		return int64(value)
	case json.Number:
		result, _ := value.Int64()
		return result
	}
	return 0
}
func (s *Server) refreshCredits(ctx context.Context, id string) (map[string]any, error) {
	token, ok := s.tokens.Get(id)
	if !ok {
		return nil, os.ErrNotExist
	}
	accountID := token.AccountID
	if accountID == "" {
		accountID = accountIDFromJWT(token.Value)
	}
	if accountID == "" {
		err := errors.New("no account id in token")
		_ = s.tokens.SetCredits(id, nil, err)
		return nil, err
	}
	credits, err := s.adobe.Credits(ctx, token.Value, accountID)
	_ = s.tokens.SetCredits(id, credits, err)
	return credits, err
}
func (s *Server) tokenCredits(w http.ResponseWriter, r *http.Request) {
	credits, err := s.refreshCredits(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, os.ErrNotExist) {
		jsonResponse(w, 404, map[string]string{"detail": "token not found"})
		return
	}
	if err != nil {
		jsonResponse(w, 502, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "token_id": chi.URLParam(r, "id"), "credits": credits})
}
func (s *Server) tokenCreditsBatch(w http.ResponseWriter, r *http.Request) {
	var body idSelection
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	ids := body.IDs
	if len(ids) == 0 {
		ids = s.tokens.ActiveIDs()
	}
	if len(ids) == 0 {
		jsonResponse(w, 400, map[string]string{"detail": "no token to refresh"})
		return
	}
	refreshed := []map[string]any{}
	failed := []map[string]any{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			credits, err := s.refreshCredits(r.Context(), id)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, map[string]any{"token_id": id, "detail": err.Error()})
			} else {
				refreshed = append(refreshed, map[string]any{"token_id": id, "credits": credits})
			}
		}()
	}
	wg.Wait()
	status := "ok"
	if len(failed) > 0 {
		status = "partial"
	}
	jsonResponse(w, 200, map[string]any{"status": status, "total": len(ids), "refreshed_count": len(refreshed), "failed_count": len(failed), "refreshed": refreshed, "failed": failed})
}
func (s *Server) tokenDelete(w http.ResponseWriter, r *http.Request) {
	if !s.removeTokenAndProfile(chi.URLParam(r, "id")) {
		jsonResponse(w, 404, map[string]string{"detail": "token not found"})
		return
	}
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func (s *Server) removeTokenAndProfile(id string) bool {
	token, ok := s.tokens.Get(id)
	if !ok {
		return false
	}
	if err := s.tokens.Remove(id); err != nil {
		return false
	}
	if token.RefreshProfileID != "" {
		_ = s.profiles.Delete(token.RefreshProfileID)
	}
	return true
}
func (s *Server) tokenStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status string `json:"status"`
	}
	if r.URL.Query().Has("status") {
		body.Status = r.URL.Query().Get("status")
	} else if !readJSON(w, r, 1<<20, &body) {
		return
	}
	if err := s.tokens.SetStatus(chi.URLParam(r, "id"), body.Status); err != nil {
		jsonResponse(w, 400, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func redacted(cfg appconfig.Config) map[string]any {
	b, _ := json.Marshal(cfg)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	out["api_key_configured"] = cfg.APIKey != ""
	out["ops_key_configured"] = cfg.OpsKey != ""
	delete(out, "api_key")
	delete(out, "ops_key")
	delete(out, "admin_password")
	delete(out, "admin_session_secret")
	return out
}
func (s *Server) configGet(w http.ResponseWriter, r *http.Request) {
	payload := redacted(s.cfg.Get())
	files, bytes := generatedStorageUsage()
	payload["generated_storage_files"] = files
	payload["generated_storage_bytes"] = bytes
	payload["generated_storage_mb"] = float64(bytes) / float64(1<<20)
	jsonResponse(w, 200, payload)
}
func (s *Server) configPut(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	var patch map[string]json.RawMessage
	if !readJSON(w, r, 2<<20, &patch) {
		return
	}
	current, _ := json.Marshal(cfg)
	var merged map[string]json.RawMessage
	_ = json.Unmarshal(current, &merged)
	for key, value := range patch {
		if key == "admin_session_secret" || key == "ops_key" || key == "api_key" || key == "admin_password" || merged[key] != nil {
			merged[key] = value
		}
	}
	data, _ := json.Marshal(merged)
	if err := json.Unmarshal(data, &cfg); err != nil {
		jsonResponse(w, 400, map[string]string{"detail": err.Error()})
		return
	}
	if err := s.cfg.Save(cfg); err != nil {
		jsonResponse(w, 400, map[string]string{"detail": err.Error()})
		return
	}
	payload := redacted(cfg)
	structural := map[string]bool{"listen_addr": true, "image_memory_budget_mb": true, "log_queue_size": true, "log_retention": true}
	restartRequired := []string{}
	for key := range patch {
		if structural[key] {
			restartRequired = append(restartRequired, key)
		}
	}
	sort.Strings(restartRequired)
	payload["restart_required"] = restartRequired
	jsonResponse(w, 200, payload)
}
func (s *Server) proxyTest(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	body := struct {
		UseProxy *bool  `json:"use_proxy"`
		Proxy    string `json:"proxy"`
	}{}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
	}
	enabled := cfg.UseProxy
	if body.UseProxy != nil {
		enabled = *body.UseProxy
	}
	proxyURL := cfg.ProxyURL
	if strings.TrimSpace(body.Proxy) != "" {
		proxyURL = strings.TrimSpace(body.Proxy)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result, err := s.adobe.TestProxy(ctx, enabled, proxyURL)
	if err != nil {
		jsonResponse(w, 502, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, result)
}
func (s *Server) logsList(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	rows, total := s.logs.List(limit, page, r.URL.Query().Get("prompt"), r.URL.Query().Get("errors_only") == "true")
	if limit < 1 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	page = max(page, 1)
	totalPages := max((total+limit-1)/limit, 1)
	jsonResponse(w, 200, map[string]any{"logs": rows, "page": page, "limit": limit, "total": total, "total_pages": totalPages, "filters": map[string]any{"prompt": strings.TrimSpace(r.URL.Query().Get("prompt")), "errors_only": r.URL.Query().Get("errors_only") == "true"}})
}
func (s *Server) logsClear(w http.ResponseWriter, r *http.Request) {
	if err := s.logs.Clear(); err != nil {
		jsonResponse(w, 500, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func (s *Server) logsStats(w http.ResponseWriter, r *http.Request) {
	duration := 24 * time.Hour
	switch r.URL.Query().Get("range") {
	case "7d":
		duration = 7 * 24 * time.Hour
	case "30d":
		duration = 30 * 24 * time.Hour
	}
	jsonResponse(w, 200, s.logs.Stats(time.Now().Add(-duration)))
}
func (s *Server) logsRunning(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 200
	}
	limit = min(limit, 1000)
	snapshot := s.scheduler.Snapshot(0)
	all, _ := snapshot["items"].([]scheduler.State)
	items := make([]scheduler.State, 0, min(len(all), limit))
	for _, item := range all {
		switch strings.ToUpper(item.Stage) {
		case "COMPLETED", "FAILED", "CANCELLED":
			continue
		default:
			items = append(items, item)
			if len(items) == limit {
				break
			}
		}
	}
	jsonResponse(w, 200, map[string]any{"items": items, "total": len(items)})
}
func (s *Server) logDetail(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	if row, ok := s.logs.Get(code); ok {
		jsonResponse(w, 200, map[string]any{"code": row.ID, "record": row, "trace": map[string]any{"operation": row.Operation, "request_params": row.RequestParams, "error_type": row.ErrorType, "error": row.Error}})
		return
	}
	jsonResponse(w, 404, map[string]string{"detail": "error code not found"})
}
func (s *Server) queue(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit == 0 {
		limit = 200
	}
	jsonResponse(w, 200, s.scheduler.Snapshot(limit))
}
func (s *Server) drain(w http.ResponseWriter, r *http.Request) {
	s.scheduler.SetDrain(true)
	jsonResponse(w, 200, map[string]string{"status": "draining"})
}
func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	s.scheduler.SetDrain(false)
	jsonResponse(w, 200, map[string]string{"status": "running"})
}
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, 200, map[string]any{"status": "ok", "cancelled": s.scheduler.Cancel(chi.URLParam(r, "id"))})
}
func (s *Server) clearCooldown(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.tokens.ClearCooldown(body.ID)
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func (s *Server) prune(w http.ResponseWriter, r *http.Request) {
	count, bytes, err := PruneGenerated(s.cfg.Get(), true)
	if err != nil {
		jsonResponse(w, 500, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "deleted_files": count, "deleted_bytes": bytes})
}
func PruneGenerated(cfg appconfig.Config, force bool) (int, int64, error) {
	dir := filepath.Join("data", "generated")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	type file struct {
		path string
		size int64
		mod  time.Time
	}
	files := []file{}
	var total int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, file{filepath.Join(dir, entry.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	hard := cfg.GeneratedMaxSizeMB << 20
	target := hard - (cfg.GeneratedPruneSizeMB << 20)
	cutoff := time.Now().Add(-time.Duration(cfg.GeneratedTTLHours) * time.Hour)
	deleted := 0
	var bytes int64
	for _, f := range files {
		expired := cfg.GeneratedTTLHours > 0 && f.mod.Before(cutoff)
		over := total >= hard || (force && total > target)
		if !expired && !over {
			continue
		}
		if os.Remove(f.path) == nil {
			deleted++
			bytes += f.size
			total -= f.size
		}
	}
	return deleted, bytes, nil
}

func generatedStorageUsage() (int, int64) {
	entries, err := os.ReadDir(filepath.Join("data", "generated"))
	if err != nil {
		return 0, 0
	}
	count := 0
	var bytes int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if info, err := entry.Info(); err == nil {
			count++
			bytes += info.Size()
		}
	}
	return count, bytes
}
func (s *Server) opsSnapshot(w http.ResponseWriter, r *http.Request) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	jsonResponse(w, 200, map[string]any{"ops_api_version": "2", "measured_at": time.Now().Unix(), "instance": map[string]any{"service": "adobe2api-go", "uptime_seconds": int64(time.Since(s.started).Seconds())}, "runtime": map[string]any{"goroutines": runtime.NumGoroutine(), "heap_alloc_bytes": mem.HeapAlloc, "heap_sys_bytes": mem.HeapSys, "gc_cycles": mem.NumGC}, "tokens": s.tokens.Summary(), "queue": s.scheduler.Snapshot(20), "metrics": s.metrics.Snapshot()})
}
func (s *Server) opsAccounts(w http.ResponseWriter, r *http.Request) {
	items := s.tokens.List()
	safe := []map[string]any{}
	for _, item := range items {
		safe = append(safe, map[string]any{"id": item["id"], "status": item["status"], "refresh_profile_name": item["refresh_profile_name"], "refresh_profile_email": item["refresh_profile_email"], "credits_available": item["credits_available"], "active_jobs": item["active_jobs"], "cooldown_remaining_seconds": item["cooldown_remaining_seconds"]})
	}
	jsonResponse(w, 200, map[string]any{"items": safe, "summary": s.tokens.Summary()})
}
func (s *Server) opsLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, total := s.logs.List(limit, 1, r.URL.Query().Get("prompt"), r.URL.Query().Get("errors_only") == "true")
	jsonResponse(w, 200, map[string]any{"ops_api_version": "2", "items": rows, "total": total})
}
