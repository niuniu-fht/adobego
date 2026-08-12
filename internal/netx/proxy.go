package netx

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// ProxyFunc resolves proxy settings for every request so config updates take
// effect without rebuilding the shared HTTP transports.
func ProxyFunc(settings func() (bool, string)) func(*http.Request) (*url.URL, error) {
	return func(*http.Request) (*url.URL, error) {
		enabled, rawURL := settings()
		if !enabled {
			return nil, nil
		}
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return nil, errors.New("proxy is enabled but proxy URL is empty")
		}
		proxyURL, err := url.Parse(rawURL)
		if err != nil {
			return nil, err
		}
		switch proxyURL.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, errors.New("proxy URL must use http, https, socks5, or socks5h")
		}
		if proxyURL.Host == "" {
			return nil, errors.New("proxy URL must include a host")
		}
		return proxyURL, nil
	}
}
