package gateway

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestRequestIsHTTPSUsesActualRequestTransport(t *testing.T) {
	plain := httptest.NewRequest(http.MethodGet, "http://example.com/login", nil)
	if requestIsHTTPS(plain) {
		t.Fatal("plain HTTP request must not use a Secure cookie")
	}

	proxied := httptest.NewRequest(http.MethodGet, "http://example.com/login", nil)
	proxied.Header.Set("X-Forwarded-Proto", "https")
	if !requestIsHTTPS(proxied) {
		t.Fatal("HTTPS reverse proxy request must use a Secure cookie")
	}

	directTLS := httptest.NewRequest(http.MethodGet, "https://example.com/login", nil)
	directTLS.TLS = &tls.ConnectionState{}
	if !requestIsHTTPS(directTLS) {
		t.Fatal("direct TLS request must use a Secure cookie")
	}
}

func TestShouldLogRequest(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/healthz", false},
		{http.MethodGet, "/api/v1/image-queue", false},
		{http.MethodGet, "/assets/tabler.min.css", false},
		{http.MethodGet, "/generated/result.png", false},
		{http.MethodPost, "/api/v1/runtime/drain", false},
		{http.MethodPost, "/api/v1/auth/login", false},
		{http.MethodPost, "/api/v1/refresh-profiles/export-cookies", false},
		{http.MethodPost, "/api/v1/generate", true},
		{http.MethodGet, "/api/v1/generate/task-1", true},
		{http.MethodPost, "/v1/images/generations", true},
		{http.MethodGet, "/v1/models", true},
	}
	for _, test := range tests {
		req := &http.Request{Method: test.method, URL: &url.URL{Path: test.path}}
		if got := shouldLogRequest(req); got != test.want {
			t.Errorf("%s %s: got %v, want %v", test.method, test.path, got, test.want)
		}
	}
}

func TestAccessKeyCompatibility(t *testing.T) {
	tests := []struct {
		name, target, header, value string
	}{
		{"bearer", "/", "Authorization", "Bearer secret"},
		{"bearer case", "/", "Authorization", "bearer secret"},
		{"openai header", "/", "X-API-Key", "secret"},
		{"gemini header", "/", "X-Goog-API-Key", "secret"},
		{"gemini query", "/?key=secret", "", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, test.target, nil)
			if test.header != "" {
				r.Header.Set(test.header, test.value)
			}
			if got := accessKey(r); got != "secret" {
				t.Fatalf("accessKey=%q", got)
			}
		})
	}
}

func TestReadJSONRejectsTrailingValueAndOversize(t *testing.T) {
	for _, test := range []struct {
		body   string
		max    int64
		status int
	}{
		{`{"ok":true} {"extra":true}`, 1024, http.StatusBadRequest},
		{`{"value":"` + strings.Repeat("x", 100) + `"}`, 16, http.StatusRequestEntityTooLarge},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
		w := httptest.NewRecorder()
		var value map[string]any
		if readJSON(w, r, test.max, &value) || w.Code != test.status {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	}
}
