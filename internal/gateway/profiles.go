package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/adobe2api/adobe2api-go/internal/store"
	"github.com/go-chi/chi/v5"
)

func (s *Server) profilesList(w http.ResponseWriter, r *http.Request) {
	profiles := s.profiles.List(true)
	linkedTokens := map[string]map[string]any{}
	for _, token := range s.tokens.List() {
		if profileID, _ := token["refresh_profile_id"].(string); profileID != "" {
			linkedTokens[profileID] = token
		}
	}
	items := make([]map[string]any, 0, len(profiles))
	var creditsAvailableTotal float64
	for _, profile := range profiles {
		encoded, _ := json.Marshal(profile)
		item := map[string]any{}
		_ = json.Unmarshal(encoded, &item)
		if token := linkedTokens[profile.ID]; token != nil {
			for _, key := range []string{"credits_total", "credits_used", "credits_available", "credits_available_until", "credits_updated_at", "credits_error"} {
				item[key] = token[key]
			}
			item["token_id"] = token["id"]
			item["token_status"] = token["status"]
			if available, ok := token["credits_available"].(*float64); ok && available != nil {
				creditsAvailableTotal += *available
			}
		}
		items = append(items, item)
	}
	jsonResponse(w, 200, map[string]any{"profiles": items, "summary": map[string]any{"total": len(items), "linked_tokens": len(linkedTokens), "credits_available_total": creditsAvailableTotal}})
}

func cookieHeader(value any) string {
	switch current := value.(type) {
	case string:
		return strings.TrimSpace(current)
	case map[string]any:
		pairs := make([]string, 0, len(current))
		for key, value := range current {
			if text := strings.TrimSpace(fmt.Sprint(value)); key != "" && text != "" {
				pairs = append(pairs, key+"="+text)
			}
		}
		sort.Strings(pairs)
		return strings.Join(pairs, "; ")
	case []any:
		pairs := make([]string, 0, len(current))
		for _, item := range current {
			row, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := strings.TrimSpace(fmt.Sprint(row["name"]))
			value := strings.TrimSpace(fmt.Sprint(row["value"]))
			if name != "" && value != "" {
				pairs = append(pairs, name+"="+value)
			}
		}
		return strings.Join(pairs, "; ")
	}
	return ""
}

func (s *Server) profileImport(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, 8<<20, &body) {
		return
	}
	name, _ := body["name"].(string)
	cookie := body["cookie"]
	headers := map[string]string{}
	endpointHeaders := map[string]string{}
	for _, key := range []string{"endpoint_headers"} {
		if rows, ok := body[key].(map[string]any); ok {
			for k, v := range rows {
				if text, ok := v.(string); ok {
					endpointHeaders[k] = text
				}
			}
		}
	}
	fireflyHeaders := map[string]string{}
	for _, key := range []string{"headers", "firefly_headers"} {
		if rows, ok := body[key].(map[string]any); ok {
			for k, v := range rows {
				if text, ok := v.(string); ok {
					fireflyHeaders[k] = text
				}
			}
		}
	}
	for k, v := range endpointHeaders {
		headers[k] = v
	}
	arp, _ := body["arp_session_id"].(string)
	if arp == "" {
		arp, _ = body["x_arp_session_id"].(string)
	}
	if arp != "" {
		fireflyHeaders["x-arp-session-id"] = arp
	}
	headers["Cookie"] = cookieHeader(cookie)
	if headers["Cookie"] == "" {
		jsonResponse(w, 400, map[string]string{"detail": "cookie is required"})
		return
	}
	account, _ := body["account"].(map[string]any)
	profile := store.RefreshProfile{Name: name, Enabled: true, Endpoint: store.RefreshEndpoint{URL: "https://adobeid-na1.services.adobe.com/ims/check/v6/token?jslVersion=v2-v0.48.0-1-g1e322cb", Method: "POST", Form: map[string]string{"client_id": "projectx_webapp", "guest_allowed": "true", "scope": "AdobeID,firefly_api,openid"}, Headers: refreshHeaders(headers)}, FireflyHeaders: fireflyHeaders, Account: account}
	profile, err := s.profiles.Save(profile)
	if err != nil {
		jsonResponse(w, 500, map[string]string{"detail": err.Error()})
		return
	}
	accessToken, _ := body["access_token"].(string)
	if accessToken != "" {
		token, tokenErr := s.tokens.UpsertAuto(profile, accessToken)
		if tokenErr != nil {
			jsonResponse(w, 500, map[string]string{"detail": tokenErr.Error()})
			return
		}
		jsonResponse(w, 200, map[string]any{"status": "ok", "profile_id": profile.ID, "name": profile.Name, "token_id": token.ID})
		return
	}
	token, refreshErr := s.refresher.Refresh(r.Context(), profile.ID)
	if refreshErr != nil {
		jsonResponse(w, 200, map[string]any{"status": "partial", "profile_id": profile.ID, "name": profile.Name, "refresh_error": refreshErr.Error()})
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "profile_id": profile.ID, "name": profile.Name, "token_id": token.ID})
}
func (s *Server) profileImportBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if !readJSON(w, r, 16<<20, &body) {
		return
	}
	if len(body.Items) == 0 {
		jsonResponse(w, 400, map[string]string{"detail": "items is required"})
		return
	}
	imported := []string{}
	failed := []map[string]any{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, item := range body.Items {
		i, item := i, item
		wg.Add(1)
		go func() {
			defer wg.Done()
			name, _ := item["name"].(string)
			cookie := item["cookie"]
			headers := map[string]string{}
			fireflyHeaders := map[string]string{}
			for _, key := range []string{"headers", "firefly_headers"} {
				if values, ok := item[key].(map[string]any); ok {
					for k, v := range values {
						if text, ok := v.(string); ok {
							fireflyHeaders[k] = text
						}
					}
				}
			}
			arp, _ := item["arp_session_id"].(string)
			if arp == "" {
				arp, _ = item["x_arp_session_id"].(string)
			}
			if arp != "" {
				fireflyHeaders["x-arp-session-id"] = arp
			}
			headers["Cookie"] = cookieHeader(cookie)
			if name == "" {
				name = fmt.Sprintf("Cookie %d", i+1)
			}
			if strings.TrimSpace(headers["Cookie"]) == "" {
				mu.Lock()
				failed = append(failed, map[string]any{"index": i, "name": name, "detail": "cookie is required"})
				mu.Unlock()
				return
			}
			account, _ := item["account"].(map[string]any)
			profile := store.RefreshProfile{Name: name, Enabled: true, Endpoint: store.RefreshEndpoint{URL: "https://adobeid-na1.services.adobe.com/ims/check/v6/token?jslVersion=v2-v0.48.0-1-g1e322cb", Method: "POST", Form: map[string]string{"client_id": "projectx_webapp", "guest_allowed": "true", "scope": "AdobeID,firefly_api,openid"}, Headers: refreshHeaders(headers)}, FireflyHeaders: fireflyHeaders, Account: account}
			profile, err := s.profiles.Save(profile)
			if err != nil {
				mu.Lock()
				failed = append(failed, map[string]any{"index": i, "name": name, "detail": err.Error()})
				mu.Unlock()
			} else {
				mu.Lock()
				imported = append(imported, profile.ID)
				mu.Unlock()
				if accessToken, _ := item["access_token"].(string); strings.TrimSpace(accessToken) != "" {
					if _, tokenErr := s.tokens.UpsertAuto(profile, strings.TrimSpace(accessToken)); tokenErr != nil {
						mu.Lock()
						failed = append(failed, map[string]any{"index": i, "name": name, "detail": tokenErr.Error()})
						mu.Unlock()
					}
				} else if _, refreshErr := s.refresher.Refresh(r.Context(), profile.ID); refreshErr != nil {
					mu.Lock()
					failed = append(failed, map[string]any{"index": i, "name": name, "detail": "refresh: " + refreshErr.Error()})
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	sort.Strings(imported)
	status := "ok"
	if len(failed) > 0 {
		status = "partial"
	}
	jsonResponse(w, 200, map[string]any{"status": status, "total": len(body.Items), "imported_count": len(imported), "failed_count": len(failed), "profile_ids": imported, "failed": failed})
}

func refreshHeaders(headers map[string]string) map[string]string {
	defaults := map[string]string{
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Content-Type":    "application/x-www-form-urlencoded;charset=UTF-8",
		"Origin":          "https://new.express.adobe.com",
		"Referer":         "https://new.express.adobe.com/",
		"User-Agent":      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36",
	}
	for key, value := range headers {
		defaults[key] = value
	}
	return defaults
}
func (s *Server) profileExport(w http.ResponseWriter, r *http.Request) {
	var body idSelection
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	ids := body.IDs
	resolved := []string{}
	for _, id := range ids {
		if token, ok := s.tokens.Get(id); ok && token.RefreshProfileID != "" {
			resolved = append(resolved, token.RefreshProfileID)
		} else {
			resolved = append(resolved, id)
		}
	}
	items := s.profiles.Export(resolved)
	jsonResponse(w, 200, map[string]any{"status": "ok", "total": len(items), "selected": len(ids) > 0, "items": items})
}
func (s *Server) profileDeleteBatch(w http.ResponseWriter, r *http.Request) {
	var body idSelection
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	deleted := []string{}
	missing := []string{}
	for _, id := range body.IDs {
		if err := s.profiles.Delete(id); err != nil {
			missing = append(missing, id)
		} else {
			deleted = append(deleted, id)
		}
	}
	status := "ok"
	if len(missing) > 0 {
		status = "partial"
	}
	jsonResponse(w, 200, map[string]any{"status": status, "deleted_count": len(deleted), "missing_count": len(missing), "deleted_ids": deleted, "missing_ids": missing})
}
func (s *Server) profileEnabledBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs     []string `json:"ids"`
		Enabled bool     `json:"enabled"`
	}
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	updated := []string{}
	missing := []string{}
	for _, id := range body.IDs {
		if err := s.profiles.SetEnabled(id, body.Enabled); err != nil {
			missing = append(missing, id)
		} else {
			updated = append(updated, id)
		}
	}
	status := "ok"
	if len(missing) > 0 {
		status = "partial"
	}
	jsonResponse(w, 200, map[string]any{"status": status, "enabled": body.Enabled, "updated_count": len(updated), "missing_count": len(missing), "updated_ids": updated, "missing_ids": missing})
}
func (s *Server) profileEnabled(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !readJSON(w, r, 1<<20, &body) {
		return
	}
	if err := s.profiles.SetEnabled(chi.URLParam(r, "id"), body.Enabled); err != nil {
		jsonResponse(w, 404, map[string]string{"detail": "profile not found"})
		return
	}
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func (s *Server) profileDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.profiles.Delete(chi.URLParam(r, "id")); err != nil {
		jsonResponse(w, 404, map[string]string{"detail": "profile not found"})
		return
	}
	jsonResponse(w, 200, map[string]string{"status": "ok"})
}
func (s *Server) profileRefresh(w http.ResponseWriter, r *http.Request) {
	result, err := s.refreshProfileWithCredits(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		jsonResponse(w, 502, map[string]string{"detail": err.Error()})
		return
	}
	jsonResponse(w, 200, result)
}

func (s *Server) refreshProfileWithCredits(ctx context.Context, profileID string) (map[string]any, error) {
	token, err := s.refresher.Refresh(ctx, profileID)
	if err != nil {
		return nil, err
	}
	credits, creditsErr := s.refreshCredits(ctx, token.ID)
	result := map[string]any{"status": "ok", "token_id": token.ID}
	if creditsErr != nil {
		result["credits_error"] = creditsErr.Error()
	} else {
		result["credits"] = credits
	}
	return result, nil
}

func (s *Server) profileRefreshBatch(w http.ResponseWriter, r *http.Request) {
	var body idSelection
	if !readJSON(w, r, 2<<20, &body) {
		return
	}
	ids := body.IDs
	if len(ids) == 0 {
		for _, profile := range s.profiles.List(true) {
			ids = append(ids, profile.ID)
		}
	}
	if len(ids) == 0 {
		jsonResponse(w, 400, map[string]string{"detail": "no Cookie profile to refresh"})
		return
	}
	refreshed := []map[string]any{}
	failed := []map[string]any{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		id := strings.TrimSpace(id)
		if id == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := s.refreshProfileWithCredits(r.Context(), id)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, map[string]any{"profile_id": id, "detail": err.Error()})
				return
			}
			result["profile_id"] = id
			refreshed = append(refreshed, result)
		}()
	}
	wg.Wait()
	status := "ok"
	if len(failed) > 0 {
		status = "partial"
	}
	jsonResponse(w, 200, map[string]any{"status": status, "total": len(ids), "refreshed_count": len(refreshed), "failed_count": len(failed), "refreshed": refreshed, "failed": failed})
}
