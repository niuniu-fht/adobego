package adobe

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
)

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
