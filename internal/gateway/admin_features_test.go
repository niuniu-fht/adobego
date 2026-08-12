package gateway

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adobe2api/adobe2api-go/internal/store"
)

func unsignedJWT(payload string) string {
	return "x." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".y"
}

func adminRequest(t *testing.T, router http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "adobe2api_session", Value: ""})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func authenticatedRequest(t *testing.T, server *Server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "adobe2api_session", Value: server.sessionValue()})
	w := httptest.NewRecorder()
	server.Router().ServeHTTP(w, req)
	return w
}

func TestAdminExportsRequireLogin(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	w := adminRequest(t, s.Router(), http.MethodPost, "/api/v1/tokens/export", `{"ids":[]}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestAdminCookieImportEntryIsAvailableFromTokenPage(t *testing.T) {
	html, err := webFiles.ReadFile("web/admin.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(html)
	for _, expected := range []string{
		`id="addCookieFromTokensBtn"`,
		`data-bs-target="#cookieModal"`,
		`id="importCookieBtn"`,
		`添加 / 导入 Cookie`,
		`id="cookieFile"`,
		`id="cookieInput"`,
	} {
		if !strings.Contains(page, expected) {
			t.Fatalf("admin page is missing Cookie import control %q", expected)
		}
	}
}

func TestTokenAndCookieExport(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	profile, err := s.profiles.Save(store.RefreshProfile{Name: "account", Enabled: true, Endpoint: store.RefreshEndpoint{Headers: map[string]string{"Cookie": "session=secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.tokens.UpsertAuto(profile, "export-token"); err != nil {
		t.Fatal(err)
	}

	w := authenticatedRequest(t, s, http.MethodPost, "/api/v1/tokens/export", `{"ids":[]}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "export-token") {
		t.Fatalf("token export status=%d body=%s", w.Code, w.Body.String())
	}
	w = authenticatedRequest(t, s, http.MethodPost, "/api/v1/refresh-profiles/export-cookies", `{"ids":[]}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "session=secret") {
		t.Fatalf("cookie export status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestRefreshProfilesExposeLinkedTokenCredits(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	profile, err := s.profiles.Save(store.RefreshProfile{Name: "credits-account", Enabled: true, Endpoint: store.RefreshEndpoint{Headers: map[string]string{"Cookie": "session=secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.tokens.UpsertAuto(profile, "credits-token")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.tokens.SetCredits(token.ID, map[string]any{"total": 100.0, "used": 25.0, "available": 75.0, "available_until": "tomorrow"}, nil); err != nil {
		t.Fatal(err)
	}

	w := authenticatedRequest(t, s, http.MethodGet, "/api/v1/refresh-profiles", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var result struct {
		Profiles []struct {
			ID               string   `json:"id"`
			TokenID          string   `json:"token_id"`
			CreditsTotal     *float64 `json:"credits_total"`
			CreditsAvailable *float64 `json:"credits_available"`
		} `json:"profiles"`
		Summary struct {
			LinkedTokens          int     `json:"linked_tokens"`
			CreditsAvailableTotal float64 `json:"credits_available_total"`
		} `json:"summary"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Profiles) != 1 || result.Profiles[0].ID != profile.ID || result.Profiles[0].TokenID != token.ID || result.Profiles[0].CreditsTotal == nil || *result.Profiles[0].CreditsTotal != 100 || result.Profiles[0].CreditsAvailable == nil || *result.Profiles[0].CreditsAvailable != 75 {
		t.Fatalf("profiles=%+v body=%s", result.Profiles, w.Body.String())
	}
	if result.Summary.LinkedTokens != 1 || result.Summary.CreditsAvailableTotal != 75 {
		t.Fatalf("summary=%+v body=%s", result.Summary, w.Body.String())
	}
}

func TestCookieBatchImportAndLinkedDelete(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	w := authenticatedRequest(t, s, http.MethodPost, "/api/v1/refresh-profiles/import-cookie-batch", `{"items":[{"name":"first","cookie":"a=1","access_token":"batch-token-1"},{"name":"second","cookie":{"b":"2"},"access_token":"batch-token-2"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", w.Code, w.Body.String())
	}
	var result struct {
		ProfileIDs []string `json:"profile_ids"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.ProfileIDs) != 2 || result.ProfileIDs[0] == "" {
		t.Fatalf("result=%+v err=%v body=%s", result, err, w.Body.String())
	}
	profile, ok := s.profiles.Get(result.ProfileIDs[0])
	if !ok {
		t.Fatal("imported profile missing")
	}
	token, err := s.tokens.UpsertAuto(profile, "linked-token")
	if err != nil {
		t.Fatal(err)
	}
	w = authenticatedRequest(t, s, http.MethodDelete, "/api/v1/tokens/"+token.ID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, ok = s.profiles.Get(profile.ID); ok {
		t.Fatal("linked refresh profile was not deleted")
	}
}

func TestAdminCompatibilityMetadata(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	if _, err := s.tokens.Add(unsignedJWT(`{"exp":4102444800,"sub":"account"}`)); err != nil {
		t.Fatal(err)
	}
	w := authenticatedRequest(t, s, http.MethodGet, "/api/v1/tokens", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"expires_at":4102444800`) {
		t.Fatalf("token metadata status=%d body=%s", w.Code, w.Body.String())
	}
	w = authenticatedRequest(t, s, http.MethodGet, "/api/v1/logs?limit=20&page=1&prompt=draw&errors_only=true", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total_pages":1`) || !strings.Contains(w.Body.String(), `"prompt":"draw"`) {
		t.Fatalf("log metadata status=%d body=%s", w.Code, w.Body.String())
	}
	w = authenticatedRequest(t, s, http.MethodGet, "/api/v1/config", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"generated_storage_bytes"`) {
		t.Fatalf("storage metadata status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestBrowserCookieArrayImport(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	w := authenticatedRequest(t, s, http.MethodPost, "/api/v1/refresh-profiles/import-cookie", `{"name":"browser","cookie":[{"name":"session","value":"secret"},{"name":"locale","value":"zh_CN"}],"access_token":"browser-token"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	profiles := s.profiles.Export(nil)
	if len(profiles) != 1 || !strings.Contains(profiles[0]["cookie"].(string), "session=secret") || !strings.Contains(profiles[0]["cookie"].(string), "locale=zh_CN") {
		t.Fatalf("profiles=%+v", profiles)
	}
}

func TestRunningLogsExposeOnlyActiveSchedulerWork(t *testing.T) {
	submitted := make(chan struct{})
	release := make(chan struct{})
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/submit":
			close(submitted)
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{"links": map[string]string{"result": upstream.URL + "/poll"}})
		case r.URL.Path == "/poll":
			_ = json.NewEncoder(w).Encode(map[string]any{"outputs": []any{map[string]any{"image": map[string]string{"presignedUrl": upstream.URL + "/image.png"}}}})
		case r.URL.Path == "/image.png":
			_, _ = io.WriteString(w, "png")
		}
	}))
	defer upstream.Close()

	s, closeServer := testServer(t, upstream.URL)
	defer closeServer()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2","prompt":"running visibility","response_format":"url"}`))
		req.Header.Set("Authorization", "Bearer test-key")
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, req)
		done <- w
	}()

	select {
	case <-submitted:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("generation did not reach submit")
	}
	w := authenticatedRequest(t, s, http.MethodGet, "/api/v1/logs/running?limit=200", "")
	var running struct {
		Items []struct {
			Stage string `json:"stage"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &running); w.Code != http.StatusOK || err != nil || running.Total != 1 || len(running.Items) != 1 || running.Items[0].Stage == "COMPLETED" || running.Items[0].Stage == "FAILED" {
		close(release)
		t.Fatalf("active work status=%d result=%+v err=%v body=%s", w.Code, running, err, w.Body.String())
	}

	close(release)
	select {
	case result := <-done:
		if result.Code != http.StatusOK {
			t.Fatalf("generation status=%d body=%s", result.Code, result.Body.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatal("generation did not finish")
	}
	w = authenticatedRequest(t, s, http.MethodGet, "/api/v1/logs/running?limit=200", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":0`) {
		t.Fatalf("finished work status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestProxyTestUsesRequestSettingsWithoutSaving(t *testing.T) {
	s, closeServer := testServer(t, "http://127.0.0.1:1")
	defer closeServer()
	before := s.cfg.Get()
	w := authenticatedRequest(t, s, http.MethodPost, "/api/v1/config/proxy-test", `{"use_proxy":true,"proxy":"not-a-proxy"}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "proxy URL must use") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	after := s.cfg.Get()
	if after.ProxyURL != before.ProxyURL || after.UseProxy != before.UseProxy {
		t.Fatalf("proxy test changed config: before=%+v after=%+v", before, after)
	}
}
