package adobe

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"time"

	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
	"github.com/adobe2api/adobe2api-go/internal/metrics"
	"github.com/adobe2api/adobe2api-go/internal/netx"
	utls "github.com/refraction-networking/utls"
)

type ErrorKind string

const (
	KindAuth          ErrorKind = "auth"
	KindRateLimit     ErrorKind = "rate_limit"
	KindQuota         ErrorKind = "quota"
	KindContentPolicy ErrorKind = "content_policy"
	KindTemporary     ErrorKind = "temporary"
	KindAmbiguous     ErrorKind = "ambiguous_submit"
	KindTerminal      ErrorKind = "terminal"
)

type Error struct {
	Kind    ErrorKind
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }
func KindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindTerminal
}

type GenerateOptions struct {
	Prompt         string
	AspectRatio    string
	Resolution     string
	ModelID        string
	ModelVersion   string
	Quality        string
	Seed           int
	SourceImageIDs []string
	RequestedSize  map[string]int
}
type Submission struct {
	PollURL     string
	JobID       string
	SubmittedAt time.Time
}
type PollResult struct {
	Completed  bool
	ImageURL   string
	Progress   float64
	RetryAfter time.Duration
	Raw        map[string]any
}

type Client struct {
	cfg       func() appconfig.Config
	sensitive *http.Client
	standard  *http.Client
	metrics   *metrics.Registry
	nonce     atomic.Uint64
}

func NewClient(cfg func() appconfig.Config, registry *metrics.Registry) (*Client, error) {
	proxy := netx.ProxyFunc(func() (bool, string) {
		current := cfg()
		return current.UseProxy, current.ProxyURL
	})
	standardTransport := &http.Transport{Proxy: proxy, DialContext: (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ForceAttemptHTTP2: true, MaxIdleConns: 512, MaxIdleConnsPerHost: 256, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 65 * time.Second, ExpectContinueTimeout: 1 * time.Second}
	utlsTransport := standardTransport.Clone()
	utlsTransport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		raw, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			raw.Close()
			return nil, err
		}
		// net/http owns this connection as HTTP/1.1. Advertising h2 here would
		// make Adobe send HTTP/2 frames that net/http then parses as an HTTP/1.x
		// response, producing malformed-response errors and submit EOFs.
		conn := utls.UClient(raw, sensitiveTLSConfig(host), utls.HelloCustom)
		spec, specErr := chromeHTTP1Spec()
		if specErr != nil {
			raw.Close()
			return nil, specErr
		}
		if specErr = conn.ApplyPreset(spec); specErr != nil {
			raw.Close()
			return nil, specErr
		}
		if err = conn.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		return conn, nil
	}
	return &Client{cfg: cfg, metrics: registry, sensitive: &http.Client{Transport: utlsTransport}, standard: &http.Client{Transport: standardTransport}}, nil
}

func sensitiveTLSConfig(host string) *utls.Config {
	return &utls.Config{ServerName: host, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
}

func chromeHTTP1Spec() (*utls.ClientHelloSpec, error) {
	spec, err := utls.UTLSIdToSpec(utls.HelloChrome_Auto)
	if err != nil {
		return nil, err
	}
	extensions := make([]utls.TLSExtension, 0, len(spec.Extensions))
	for _, extension := range spec.Extensions {
		switch typed := extension.(type) {
		case *utls.ALPNExtension:
			typed.AlpnProtocols = []string{"http/1.1"}
			extensions = append(extensions, typed)
		case *utls.ApplicationSettingsExtension:
			// Chrome advertises ALPS for h2; omit it when forcing HTTP/1.1.
			continue
		default:
			extensions = append(extensions, extension)
		}
	}
	spec.Extensions = extensions
	return &spec, nil
}

func browserHeaders(req *http.Request, token, apiKey string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Origin", "https://new.express.adobe.com")
	req.Header.Set("Referer", "https://new.express.adobe.com/")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
}
func (c *Client) do(req *http.Request, sensitive bool) (*http.Response, error) {
	start := time.Now()
	var resp *http.Response
	var err error
	if sensitive {
		resp, err = c.sensitive.Do(req)
	} else {
		resp, err = c.standard.Do(req)
	}
	c.metrics.Observe("adobe_http", time.Since(start))
	return resp, err
}
func readError(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return strings.TrimSpace(string(b))
}
func classify(status int, body string) error {
	lower := strings.ToLower(body)
	switch {
	case status == 401 || status == 403:
		return &Error{Kind: KindAuth, Status: status, Message: "Adobe authentication failed"}
	case strings.Contains(lower, "image_unsafe") || strings.Contains(lower, "privacy_error") || strings.Contains(lower, "content_policy"):
		return &Error{Kind: KindContentPolicy, Status: status, Message: "Your request was rejected by the content policy."}
	case status == 429:
		return &Error{Kind: KindRateLimit, Status: status, Message: "Too many requests. Please try again later."}
	case strings.Contains(lower, "quota") || strings.Contains(lower, "credit"):
		return &Error{Kind: KindQuota, Status: status, Message: "Adobe quota exhausted"}
	case status == 408 || status == 451 || status >= 500 || isAdobeOverload(body):
		return &Error{Kind: KindTemporary, Status: status, Message: fmt.Sprintf("Adobe temporary error: %d %s", status, body)}
	default:
		return &Error{Kind: KindTerminal, Status: status, Message: fmt.Sprintf("Adobe request failed: %d %s", status, body)}
	}
}

func isAdobeOverload(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "system under load") || strings.Contains(lower, "timeout_error") || strings.Contains(lower, "service unavailable")
}

func (c *Client) Upload(ctx context.Context, token, mime string, reader io.Reader, size int64) (string, error) {
	cfg := c.cfg()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.AdobeUploadURL, reader)
	if err != nil {
		return "", err
	}
	browserHeaders(req, token, cfg.AdobeAPIKey)
	req.Header.Set("Content-Type", mime)
	if size >= 0 {
		req.ContentLength = size
	}
	resp, err := c.do(req, true)
	if err != nil {
		return "", &Error{Kind: KindTemporary, Message: "Adobe upload transport: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", classify(resp.StatusCode, readError(resp))
	}
	var data map[string]any
	if err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&data); err != nil {
		return "", err
	}
	if id, _ := data["id"].(string); id != "" {
		return id, nil
	}
	for _, key := range []string{"images", "assets", "files"} {
		if rows, ok := data[key].([]any); ok && len(rows) > 0 {
			if row, ok := rows[0].(map[string]any); ok {
				if id, _ := row["id"].(string); id != "" {
					return id, nil
				}
			}
		}
	}
	return "", &Error{Kind: KindTerminal, Message: "Adobe upload succeeded without image id"}
}

func (c *Client) Submit(ctx context.Context, token string, opt GenerateOptions) (Submission, error) {
	cfg := c.cfg()
	payload := BuildPayload(opt)
	body, err := json.Marshal(payload)
	if err != nil {
		return Submission{}, err
	}
	sessionID := fmt.Sprintf("ff_%x_%d", time.Now().UnixNano(), c.nonce.Add(1))
	attempts := cfg.SubmitNetworkAttempts
	if attempts < 1 {
		attempts = 1
	}
	var resp *http.Response
	var responseError error
	for attempt := 1; attempt <= attempts; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, cfg.AdobeSubmitURL, bytes.NewReader(body))
		if reqErr != nil {
			return Submission{}, reqErr
		}
		browserHeaders(req, token, cfg.AdobeAPIKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-arp-session-id", sessionID)
		resp, err = c.do(req, true)
		if err == nil {
			if resp.StatusCode == http.StatusOK {
				break
			}
			bodyText := readError(resp)
			_ = resp.Body.Close()
			responseError = classify(resp.StatusCode, bodyText)
			if !isAdobeOverload(bodyText) && resp.StatusCode != http.StatusRequestTimeout {
				return Submission{}, responseError
			}
			if attempt == attempts {
				return Submission{}, responseError
			}
		}
		if attempt < attempts {
			c.sensitive.CloseIdleConnections()
			c.metrics.Retry()
		}
	}
	if err != nil {
		return Submission{}, &Error{Kind: KindTemporary, Message: fmt.Sprintf("Adobe submit transport failed after %d attempt(s): %v", attempts, err)}
	}
	defer resp.Body.Close()
	var data map[string]any
	if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&data); err != nil {
		return Submission{}, err
	}
	poll := resp.Header.Get("x-override-status-link")
	if poll == "" {
		if links, ok := data["links"].(map[string]any); ok {
			switch v := links["result"].(type) {
			case string:
				poll = v
			case map[string]any:
				poll, _ = v["href"].(string)
			}
		}
	}
	if poll == "" {
		return Submission{}, &Error{Kind: KindTerminal, Message: "Adobe submit response has no poll URL"}
	}
	u, _ := url.Parse(poll)
	return Submission{PollURL: poll, JobID: path.Base(u.Path), SubmittedAt: time.Now()}, nil
}

func (c *Client) Poll(ctx context.Context, token string, submission Submission) (PollResult, error) {
	cfg := c.cfg()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, submission.PollURL, nil)
	if err != nil {
		return PollResult{}, err
	}
	browserHeaders(req, token, cfg.AdobeAPIKey)
	resp, err := c.do(req, true)
	if err != nil {
		return PollResult{}, &Error{Kind: KindTemporary, Message: "Adobe poll transport: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return PollResult{}, classify(resp.StatusCode, readError(resp))
	}
	var data map[string]any
	if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&data); err != nil {
		return PollResult{}, err
	}
	if rows, ok := data["outputs"].([]any); ok && len(rows) > 0 {
		if row, ok := rows[0].(map[string]any); ok {
			if image, ok := row["image"].(map[string]any); ok {
				if imageURL, _ := image["presignedUrl"].(string); imageURL != "" {
					return PollResult{Completed: true, ImageURL: imageURL, Progress: 100, Raw: data}, nil
				}
			}
		}
	}
	status := strings.ToUpper(fmt.Sprint(data["status"]))
	if status == "FAILED" || status == "CANCELLED" || status == "ERROR" {
		return PollResult{}, &Error{Kind: KindTerminal, Message: "Adobe image job failed"}
	}
	progress := 0.0
	switch v := data["progress"].(type) {
	case float64:
		progress = v
	case json.Number:
		progress, _ = v.Float64()
	}
	return PollResult{Progress: progress, RetryAfter: time.Duration(cfg.PollIntervalSeconds) * time.Second, Raw: data}, nil
}

func (c *Client) Download(ctx context.Context, imageURL string, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.do(req, false)
	if err != nil {
		return 0, &Error{Kind: KindTemporary, Message: "image download: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, classify(resp.StatusCode, readError(resp))
	}
	n, err := io.Copy(w, resp.Body)
	c.metrics.BytesOut(n)
	return n, err
}

func (c *Client) Credits(ctx context.Context, token, accountID string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://firefly.adobe.io/v1/credits/balance", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-api-key", "SunbreakWebUI1")
	req.Header.Set("x-account-id", accountID)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
	resp, err := c.do(req, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, classify(resp.StatusCode, readError(resp))
	}
	var payload map[string]any
	if err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	total, _ := payload["total"].(map[string]any)
	quota, _ := total["quota"].(map[string]any)
	return map[string]any{"total": quota["total"], "used": quota["used"], "available": quota["available"], "available_until": total["availableUntil"], "plan": total["planCap"], "updated_at": time.Now().Unix()}, nil
}

func (c *Client) TestProxy(ctx context.Context, enabled bool, proxyURL string) (map[string]any, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://firefly.adobe.io/", nil)
	if err != nil {
		return nil, err
	}
	transport, ok := c.standard.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("Adobe transport is unavailable")
	}
	testTransport := transport.Clone()
	testTransport.Proxy = netx.ProxyFunc(func() (bool, string) { return enabled, proxyURL })
	defer testTransport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: testTransport}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return map[string]any{"status": "ok", "http_status": resp.StatusCode, "latency_ms": time.Since(start).Milliseconds(), "proxy": proxyURL, "use_proxy": enabled}, nil
}

func (c *Client) SelectSubject(ctx context.Context, token, imageID string) (string, error) {
	payload := map[string]any{"image": map[string]string{"id": imageID}, "softMask": true}
	data, err := c.JSON(ctx, http.MethodPost, c.cfg().AdobeMaskURL, token, payload)
	if err != nil {
		return "", err
	}
	if rows, ok := data["masks"].([]any); ok && len(rows) > 0 {
		if row, ok := rows[0].(map[string]any); ok {
			if maskURL, _ := row["presignedUrl"].(string); maskURL != "" {
				return maskURL, nil
			}
		}
	}
	return "", &Error{Kind: KindTerminal, Message: "mask response has no presigned URL"}
}

func (c *Client) JSON(ctx context.Context, method, target, token string, payload any) (map[string]any, error) {
	var reader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	browserHeaders(req, token, c.cfg().AdobeAPIKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.do(req, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, classify(resp.StatusCode, readError(resp))
	}
	var out map[string]any
	if resp.StatusCode == 204 {
		return map[string]any{}, nil
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out)
	return out, err
}

func (c *Client) PutBytes(ctx context.Context, target, token, mime string, payload []byte) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	browserHeaders(req, token, c.cfg().AdobeAPIKey)
	req.Header.Set("Content-Type", mime)
	req.ContentLength = int64(len(payload))
	resp, err := c.do(req, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, classify(resp.StatusCode, readError(resp))
	}
	return map[string]string{"etag": resp.Header.Get("etag"), "version": firstHeader(resp.Header, "revision", "x-revision"), "md5": firstHeader(resp.Header, "content-md5", "x-content-md5")}, nil
}

func firstHeader(headers http.Header, names ...string) string {
	for _, name := range names {
		if value := headers.Get(name); value != "" {
			return value
		}
	}
	return ""
}
