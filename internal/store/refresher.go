package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	expressOrigin = "https://new.express.adobe.com"
	clioOrigin    = "https://firefly.adobe.com"
	clioClientID  = "clio-playground-web"
	clioScope     = "AdobeID,firefly_api,openid,pps.read,pps.write,additional_info.projectedProductContext,additional_info.ownerOrg,uds_read,uds_write,ab.manage,read_organizations,additional_info.roles,account_cluster.read,creative_production,tk_platform,tk_platform_sync,profile"
	browserUA     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"
)

type Refresher struct {
	profiles *Profiles
	tokens   *Pool
	interval func() time.Duration
	client   *http.Client
	stop     chan struct{}
	wg       sync.WaitGroup
}

func NewRefresher(profiles *Profiles, tokens *Pool, interval func() time.Duration, proxy ...func(*http.Request) (*url.URL, error)) *Refresher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if len(proxy) > 0 {
		transport.Proxy = proxy[0]
	}
	return &Refresher{profiles: profiles, tokens: tokens, interval: interval, client: &http.Client{Transport: transport, Timeout: 60 * time.Second}, stop: make(chan struct{})}
}
func (r *Refresher) Start() { r.wg.Add(1); go r.loop() }
func (r *Refresher) Close() { close(r.stop); r.wg.Wait() }
func (r *Refresher) loop() {
	defer r.wg.Done()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-timer.C:
			for _, p := range r.profiles.List(false) {
				if p.Enabled {
					ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
					_, _ = r.Refresh(ctx, p.ID)
					cancel()
				}
			}
			timer.Reset(r.interval())
		}
	}
}
func (r *Refresher) Refresh(ctx context.Context, id string) (Token, error) {
	profile, ok := r.profiles.Get(id)
	if !ok {
		return Token{}, errors.New("profile not found")
	}
	form := url.Values{}
	for k, v := range profile.Endpoint.Form {
		form.Set(k, v)
	}
	data, status, err := r.exchange(ctx, profile, form, expressOrigin)
	if err != nil {
		r.fail(profile, err)
		return Token{}, err
	}
	access := strings.TrimSpace(stringValue(data["access_token"]))
	if access == "" {
		err = refreshPayloadError(data, status)
		r.fail(profile, err)
		return Token{}, err
	}

	accountID := jwtAccountID(access)
	if accountID != "" && isAdobeRefreshURL(profile.Endpoint.URL) {
		clioForm := url.Values{"client_id": {clioClientID}, "scope": {clioScope}, "user_id": {accountID}}
		if selected, _, clioErr := r.exchange(ctx, profile, clioForm, clioOrigin); clioErr == nil {
			if candidate := strings.TrimSpace(stringValue(selected["access_token"])); candidate != "" {
				access = candidate
			}
		}
	}
	profile.Account = mergeRefreshAccount(profile.Account, data, accountID)
	if displayName := strings.TrimSpace(stringValue(profile.Account["display_name"])); displayName != "" {
		profile.Name = displayName
	} else if email := strings.TrimSpace(stringValue(profile.Account["email"])); email != "" {
		profile.Name = email
	}
	_ = r.profiles.SetAccount(profile.ID, profile.Account)
	token, err := r.tokens.UpsertAuto(profile, access)
	if err != nil {
		return Token{}, err
	}
	_ = r.profiles.SetState(id, map[string]any{"last_attempt_at": time.Now().Unix(), "last_success_at": time.Now().Unix(), "next_retry_at": time.Now().Add(r.interval()).Unix(), "consecutive_failures": 0, "last_error": ""})
	return token, nil
}

func (r *Refresher) exchange(ctx context.Context, profile RefreshProfile, form url.Values, origin string) (map[string]any, int, error) {
	method := profile.Endpoint.Method
	if method == "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, profile.Endpoint.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	for key, value := range profile.Endpoint.Headers {
		req.Header.Set(key, value)
	}
	setDefaultHeader(req.Header, "Accept", "*/*")
	setDefaultHeader(req.Header, "Accept-Language", "en-US,en;q=0.9")
	setDefaultHeader(req.Header, "Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	setDefaultHeader(req.Header, "User-Agent", browserUA)
	if isAdobeRefreshURL(profile.Endpoint.URL) {
		req.Header.Set("Origin", origin)
		req.Header.Set("Referer", origin+"/")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var data map[string]any
	if err = json.Unmarshal(body, &data); err != nil {
		if resp.StatusCode != http.StatusOK {
			return nil, resp.StatusCode, fmt.Errorf("refresh request failed: HTTP %d", resp.StatusCode)
		}
		return nil, resp.StatusCode, errors.New("refresh response is not valid json")
	}
	if resp.StatusCode != http.StatusOK {
		return data, resp.StatusCode, refreshPayloadError(data, resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

func setDefaultHeader(header http.Header, key, value string) {
	if header.Get(key) == "" {
		header.Set(key, value)
	}
}

func isAdobeRefreshURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(parsed.Hostname(), "adobeid-na1.services.adobe.com") && strings.HasPrefix(parsed.Path, "/ims/check/v6/token")
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func refreshPayloadError(data map[string]any, status int) error {
	code := strings.TrimSpace(stringValue(data["error"]))
	if code == "" {
		code = strings.TrimSpace(stringValue(data["error_code"]))
	}
	detail := strings.TrimSpace(stringValue(data["error_description"]))
	if detail == "" {
		detail = strings.TrimSpace(stringValue(data["message"]))
	}
	if code != "" && detail != "" {
		return fmt.Errorf("Adobe refresh failed: %s: %s", code, detail)
	}
	if code != "" {
		return fmt.Errorf("Adobe refresh failed: %s", code)
	}
	if status != http.StatusOK {
		return fmt.Errorf("refresh request failed: HTTP %d", status)
	}
	return errors.New("refresh response missing access_token")
}

func jwtAccountID(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	for _, key := range []string{"user_id", "aa_id", "sub"} {
		if value := strings.TrimSpace(stringValue(claims[key])); value != "" {
			return value
		}
	}
	return ""
}

func mergeRefreshAccount(current, data map[string]any, accountID string) map[string]any {
	merged := map[string]any{}
	for key, value := range current {
		merged[key] = value
	}
	for target, keys := range map[string][]string{
		"display_name": {"displayName", "name"},
		"email":        {"email"},
		"user_id":      {"userId", "user_id"},
	} {
		for _, key := range keys {
			if value := strings.TrimSpace(stringValue(data[key])); value != "" {
				merged[target] = value
				break
			}
		}
	}
	if strings.TrimSpace(stringValue(merged["user_id"])) == "" && accountID != "" {
		merged["user_id"] = accountID
	}
	merged["source"] = "cookie_refresh"
	merged["updated_at"] = time.Now().Unix()
	return merged
}
func (r *Refresher) fail(profile RefreshProfile, err error) {
	fails := 1
	if v, ok := profile.State["consecutive_failures"].(float64); ok {
		fails = int(v) + 1
	}
	_ = r.profiles.SetState(profile.ID, map[string]any{"last_attempt_at": time.Now().Unix(), "next_retry_at": time.Now().Add(time.Duration(fails) * time.Minute).Unix(), "consecutive_failures": fails, "last_error": err.Error()})
}
