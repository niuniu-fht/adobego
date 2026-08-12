package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func refreshResponse(status int, payload string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
}

func refreshJWT(userID string) string {
	payload, _ := json.Marshal(map[string]string{"user_id": userID})
	return "x." + base64.RawURLEncoding.EncodeToString(payload) + ".y"
}

func TestRefresherUpsertsToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "session=test" {
			t.Errorf("cookie=%s", r.Header.Get("Cookie"))
		}
		json.NewEncoder(w).Encode(map[string]string{"access_token": "new-token"})
	}))
	defer server.Close()
	root := t.TempDir()
	profiles, _ := OpenProfiles(filepath.Join(root, "profiles.json"))
	profile := RefreshProfile{ID: "p1", Name: "account", Enabled: true, Endpoint: RefreshEndpoint{URL: server.URL, Method: "POST", Form: map[string]string{"client_id": "test"}, Headers: map[string]string{"Cookie": "session=test"}}}
	if err := profiles.Put(profile); err != nil {
		t.Fatal(err)
	}
	tokens, _ := OpenTokenPool(filepath.Join(root, "tokens.json"))
	refresher := NewRefresher(profiles, tokens, func() time.Duration { return time.Hour })
	token, err := refresher.Refresh(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	if token.Value != "new-token" || tokens.Available() != 1 {
		t.Fatalf("token=%+v summary=%v", token, tokens.Summary())
	}
}

func TestRefresherMatchesExpressThenClioExchange(t *testing.T) {
	root := t.TempDir()
	profiles, _ := OpenProfiles(filepath.Join(root, "profiles.json"))
	profile := RefreshProfile{ID: "p1", Name: "account", Enabled: true, Endpoint: RefreshEndpoint{
		URL:    "https://adobeid-na1.services.adobe.com/ims/check/v6/token?jslVersion=test",
		Method: http.MethodPost, Form: map[string]string{"client_id": "projectx_webapp", "guest_allowed": "true", "scope": "AdobeID,firefly_api,openid"},
		Headers: map[string]string{"Cookie": "session=test"},
	}}
	if err := profiles.Put(profile); err != nil {
		t.Fatal(err)
	}
	tokens, _ := OpenTokenPool(filepath.Join(root, "tokens.json"))
	refresher := NewRefresher(profiles, tokens, func() time.Duration { return time.Hour })
	expressToken := refreshJWT("USER-ID")
	calls := 0
	refresher.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(body))
		if req.Header.Get("Cookie") != "session=test" || req.Header.Get("User-Agent") != browserUA {
			t.Fatalf("refresh browser headers=%v", req.Header)
		}
		switch calls {
		case 1:
			if req.Header.Get("Origin") != expressOrigin || req.Header.Get("Referer") != expressOrigin+"/" || form.Get("client_id") != "projectx_webapp" || form.Get("guest_allowed") != "true" {
				t.Fatalf("express origin=%q referer=%q form=%v", req.Header.Get("Origin"), req.Header.Get("Referer"), form)
			}
			return refreshResponse(http.StatusOK, `{"access_token":"`+expressToken+`","displayName":"Adobe User","email":"user@example.com"}`), nil
		case 2:
			if req.Header.Get("Origin") != clioOrigin || req.Header.Get("Referer") != clioOrigin+"/" || form.Get("client_id") != clioClientID || form.Get("user_id") != "USER-ID" || form.Has("guest_allowed") {
				t.Fatalf("clio origin=%q referer=%q form=%v", req.Header.Get("Origin"), req.Header.Get("Referer"), form)
			}
			return refreshResponse(http.StatusOK, `{"access_token":"CLIO-TOKEN"}`), nil
		default:
			t.Fatalf("unexpected refresh call %d", calls)
			return nil, nil
		}
	})

	token, err := refresher.Refresh(context.Background(), profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || token.Value != "CLIO-TOKEN" || token.AccountID != "USER-ID" || token.RefreshProfileEmail != "user@example.com" || token.RefreshProfileName != "Adobe User" {
		t.Fatalf("calls=%d token=%+v", calls, token)
	}
}

func TestRefresherReturnsAdobePayloadError(t *testing.T) {
	root := t.TempDir()
	profiles, _ := OpenProfiles(filepath.Join(root, "profiles.json"))
	profile := RefreshProfile{ID: "p1", Name: "account", Enabled: true, Endpoint: RefreshEndpoint{URL: "https://adobeid-na1.services.adobe.com/ims/check/v6/token", Method: http.MethodPost, Form: map[string]string{"client_id": "projectx_webapp"}, Headers: map[string]string{"Cookie": "session=test"}}}
	_ = profiles.Put(profile)
	tokens, _ := OpenTokenPool(filepath.Join(root, "tokens.json"))
	refresher := NewRefresher(profiles, tokens, func() time.Duration { return time.Hour })
	refresher.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Origin") != expressOrigin {
			t.Fatalf("origin=%q", req.Header.Get("Origin"))
		}
		return refreshResponse(http.StatusOK, `{"error":"invalid_credentials","error_description":"Invalid referer or origin"}`), nil
	})

	_, err := refresher.Refresh(context.Background(), profile.ID)
	if err == nil || err.Error() != "Adobe refresh failed: invalid_credentials: Invalid referer or origin" {
		t.Fatalf("err=%v", err)
	}
	stored, _ := profiles.Get(profile.ID)
	if stored.State["last_error"] != err.Error() {
		t.Fatalf("state=%v", stored.State)
	}
}

func TestRefresherFallsBackToExpressTokenWhenClioFails(t *testing.T) {
	root := t.TempDir()
	profiles, _ := OpenProfiles(filepath.Join(root, "profiles.json"))
	profile := RefreshProfile{ID: "p1", Name: "account", Enabled: true, Endpoint: RefreshEndpoint{URL: "https://adobeid-na1.services.adobe.com/ims/check/v6/token", Method: http.MethodPost, Form: map[string]string{"client_id": "projectx_webapp"}, Headers: map[string]string{"Cookie": "session=test"}}}
	_ = profiles.Put(profile)
	tokens, _ := OpenTokenPool(filepath.Join(root, "tokens.json"))
	refresher := NewRefresher(profiles, tokens, func() time.Duration { return time.Hour })
	expressToken := refreshJWT("USER-ID")
	calls := 0
	refresher.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return refreshResponse(http.StatusOK, `{"access_token":"`+expressToken+`"}`), nil
		}
		return refreshResponse(http.StatusInternalServerError, `{"error":"temporary"}`), nil
	})

	token, err := refresher.Refresh(context.Background(), profile.ID)
	if err != nil || token.Value != expressToken || calls != 2 {
		t.Fatalf("calls=%d token=%+v err=%v", calls, token, err)
	}
}
