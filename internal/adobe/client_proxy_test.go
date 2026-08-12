package adobe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
	utls "github.com/refraction-networking/utls"
)

func TestSensitiveTLSOnlyAdvertisesHTTP11(t *testing.T) {
	cfg := sensitiveTLSConfig("firefly.adobe.io")
	if len(cfg.NextProtos) != 1 || cfg.NextProtos[0] != "http/1.1" {
		t.Fatalf("next protos = %v", cfg.NextProtos)
	}
	spec, err := chromeHTTP1Spec()
	if err != nil {
		t.Fatal(err)
	}
	for _, extension := range spec.Extensions {
		switch typed := extension.(type) {
		case *utls.ALPNExtension:
			if len(typed.AlpnProtocols) != 1 || typed.AlpnProtocols[0] != "http/1.1" {
				t.Fatalf("ALPN protocols = %v", typed.AlpnProtocols)
			}
		case *utls.ApplicationSettingsExtension:
			t.Fatal("HTTP/1.1 fingerprint must not advertise h2 ALPS")
		}
	}
}

func TestSubmitRetriesTransportEOFWithSamePayload(t *testing.T) {
	var attempts atomic.Int32
	var firstBody string
	var firstHeaders http.Header
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if attempts.Add(1) == 1 {
			firstBody = string(body)
			firstHeaders = r.Header.Clone()
			hijacker := w.(http.Hijacker)
			conn, _, _ := hijacker.Hijack()
			_ = conn.Close()
			return
		}
		if string(body) != firstBody {
			t.Errorf("retried payload changed: first=%s second=%s", firstBody, body)
		}
		for _, name := range []string{"x-arp-session-id", "x-nonce", "sec-ch-ua", "sec-ch-ua-platform", "User-Agent"} {
			if got, want := r.Header.Get(name), firstHeaders.Get(name); got == "" || got != want {
				t.Errorf("retried header %s changed or missing: first=%q second=%q", name, want, got)
			}
		}
		w.Header().Set("x-override-status-link", serverURL(r)+"/status/job-1")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	cfg := appconfig.Default()
	cfg.UseProxy = false
	cfg.AdobeSubmitURL = server.URL + "/submit"
	cfg.SubmitNetworkAttempts = 3
	client, err := NewClient(func() appconfig.Config { return cfg }, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"user_id":"user-123"}`))
	token := "header." + claims + ".signature"
	result, err := client.Submit(context.Background(), token, GenerateOptions{Prompt: "draw", AspectRatio: "auto", Resolution: "auto", ModelID: "gpt-image", ModelVersion: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 || result.JobID != "job-1" {
		t.Fatalf("attempts=%d result=%+v", attempts.Load(), result)
	}
}

func TestSubmitHeadersMatchRemoteAdobeProfile(t *testing.T) {
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"user_id":"user-123"}`))
	token := "header." + claims + ".signature"
	prompt := "draw a cat"
	client := &Client{arpPIDs: make(map[string]int)}
	sessionID, err := client.buildRemoteARPSessionID(token)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(sessionID)
	if err != nil {
		t.Fatalf("ARP session is not standard base64: %v", err)
	}
	var session map[string]string
	if err = json.Unmarshal(raw, &session); err != nil {
		t.Fatalf("ARP session is not JSON: %v", err)
	}
	if session["sid"] == "" || !strings.Contains(session["ark"], "|r=ap-southeast-1|") || !strings.HasSuffix(session["ftr"], "_UDF43-m4_31ck__tt") {
		t.Fatalf("unexpected ARP session: %#v", session)
	}

	req := httptest.NewRequest(http.MethodPost, "https://firefly-3p.ff.adobe.io/v2/3p-images/generate-async", nil)
	fingerprint := adobeFingerprints[0]
	submitHeaders(req, token, "projectx_webapp", prompt, sessionID, fingerprint)
	for name, want := range map[string]string{
		"Authorization":      "Bearer " + token,
		"x-api-key":          "projectx_webapp",
		"x-arp-session-id":   sessionID,
		"Origin":             "https://new.express.adobe.com",
		"Referer":            "https://new.express.adobe.com/",
		"sec-ch-ua":          fingerprint.secCHUA,
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": fingerprint.platform,
		"sec-fetch-site":     "cross-site",
		"sec-fetch-mode":     "cors",
		"sec-fetch-dest":     "empty",
		"User-Agent":         fingerprint.userAgent(),
	} {
		if got := req.Header.Get(name); got != want {
			t.Errorf("header %s=%q want %q", name, got, want)
		}
	}
	wantNonce := sha256.Sum256([]byte("user-123-" + prompt))
	if got := req.Header.Get("x-nonce"); got != hex.EncodeToString(wantNonce[:]) {
		t.Errorf("x-nonce=%q", got)
	}
}

func TestSubmitRetriesAdobeSystemUnderLoad(t *testing.T) {
	var attempts atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusRequestTimeout)
			_, _ = io.WriteString(w, `{"error_code":"timeout_error","message":"system under load"}`)
			return
		}
		w.Header().Set("x-override-status-link", server.URL+"/status/job-2")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	cfg := appconfig.Default()
	cfg.UseProxy = false
	cfg.AdobeSubmitURL = server.URL + "/submit"
	cfg.SubmitNetworkAttempts = 3
	client, err := NewClient(func() appconfig.Config { return cfg }, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Submit(context.Background(), "token", GenerateOptions{Prompt: "draw", AspectRatio: "auto", Resolution: "auto", ModelID: "gpt-image", ModelVersion: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 || result.JobID != "job-2" {
		t.Fatalf("attempts=%d result=%+v", attempts.Load(), result)
	}
}

func TestClassifyAdobeTimeoutAsTemporary(t *testing.T) {
	err := classify(http.StatusRequestTimeout, `{"error_code":"timeout_error","message":"system under load"}`)
	if KindOf(err) != KindTemporary {
		t.Fatalf("kind=%s err=%v", KindOf(err), err)
	}
}

func serverURL(r *http.Request) string {
	return "http://" + r.Host
}

func TestDownloadUsesConfiguredProxy(t *testing.T) {
	var requests atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.String() != "http://unreachable.invalid/image.png" {
			t.Errorf("proxy target = %q", r.URL.String())
		}
		_, _ = w.Write([]byte("proxied-image"))
	}))
	defer proxy.Close()

	cfg := appconfig.Default()
	cfg.UseProxy = true
	cfg.ProxyURL = proxy.URL
	client, err := NewClient(func() appconfig.Config { return cfg }, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, err = client.Download(context.Background(), "http://unreachable.invalid/image.png", &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "proxied-image" || requests.Load() != 1 {
		t.Fatalf("output=%q proxy_requests=%d", output.String(), requests.Load())
	}
}

func TestSensitiveHTTPSUsesConfiguredProxy(t *testing.T) {
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "unreachable.invalid:443" {
			t.Errorf("proxy request method=%q host=%q", r.Method, r.Host)
		}
		connects.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "proxy-connect-observed")
	}))
	defer proxy.Close()

	cfg := appconfig.Default()
	cfg.UseProxy = true
	cfg.ProxyURL = proxy.URL
	client, err := NewClient(func() appconfig.Config { return cfg }, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.JSON(context.Background(), http.MethodGet, "https://unreachable.invalid/sensitive", "token", nil)
	if err == nil || connects.Load() != 1 {
		t.Fatalf("err=%v proxy_connects=%d", err, connects.Load())
	}
}
