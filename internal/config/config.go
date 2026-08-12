package config

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

type Config struct {
	ListenAddr               string            `json:"listen_addr"`
	PublicBaseURL            string            `json:"public_base_url"`
	APIKey                   string            `json:"api_key"`
	AdminUsername            string            `json:"admin_username"`
	AdminPassword            string            `json:"admin_password"`
	AdminSessionSecret       string            `json:"admin_session_secret"`
	OpsKey                   string            `json:"ops_key"`
	ProxyURL                 string            `json:"proxy"`
	UseProxy                 bool              `json:"use_proxy"`
	AdobeAPIKey              string            `json:"adobe_api_key"`
	AdobeSubmitURL           string            `json:"adobe_submit_url"`
	AdobeUploadURL           string            `json:"adobe_upload_url"`
	AdobeMaskURL             string            `json:"adobe_mask_url"`
	AdobeEntityURL           string            `json:"adobe_entity_url"`
	ImageDeliveryMode        string            `json:"image_delivery_mode"`
	GenerateTimeoutSeconds   int               `json:"generate_timeout_seconds"`
	PollIntervalSeconds      int               `json:"image_poll_interval_seconds"`
	RetryEnabled             bool              `json:"retry_enabled"`
	RetryMaxAttempts         int               `json:"retry_max_attempts"`
	RetryBackoffSeconds      float64           `json:"retry_backoff_seconds"`
	RetryOnStatusCodes       []int             `json:"retry_on_status_codes"`
	RetryOnErrorTypes        []string          `json:"retry_on_error_types"`
	RateLimitCooldownSeconds int               `json:"image_rate_limit_cooldown_seconds"`
	RateLimitWaitSeconds     int               `json:"image_rate_limit_wait_seconds"`
	NetworkRetrySeconds      int               `json:"image_network_retry_seconds"`
	SubmitRateLimitWait      int               `json:"image_submit_rate_limit_wait_seconds"`
	SubmitNetworkRetry       int               `json:"image_submit_network_retry_seconds"`
	SubmitNetworkAttempts    int               `json:"image_submit_network_max_attempts"`
	DownloadAttempts         int               `json:"image_download_attempts"`
	AutoReplacementEnabled   bool              `json:"auto_replacement_enabled"`
	MemoryBudgetMB           int64             `json:"image_memory_budget_mb"`
	MaxRequestBodyMB         int64             `json:"max_request_body_mb"`
	GeneratedMaxSizeMB       int64             `json:"generated_max_size_mb"`
	GeneratedPruneSizeMB     int64             `json:"generated_prune_size_mb"`
	GeneratedTTLHours        int               `json:"generated_ttl_hours"`
	LogRetention             int               `json:"log_retention"`
	LogQueueSize             int               `json:"log_queue_size"`
	TokenRotationStrategy    string            `json:"token_rotation_strategy"`
	GPTImageQuality          string            `json:"gpt_image_quality"`
	GPTImageModelQualities   map[string]string `json:"gpt_image_model_qualities"`
	RefreshIntervalHours     int               `json:"refresh_interval_hours"`
	ShutdownGraceSeconds     int               `json:"shutdown_grace_seconds"`
}

func Default() Config {
	return Config{
		ListenAddr: ":6001", PublicBaseURL: "http://127.0.0.1:6001", APIKey: "projectx_webapp",
		AdminUsername: "admin", AdminPassword: "admin", AdminSessionSecret: "change-me", ProxyURL: "http://127.0.0.1:7890", UseProxy: true,
		AdobeAPIKey: "projectx_webapp", AdobeSubmitURL: "https://firefly-3p.ff.adobe.io/v2/3p-images/generate-async",
		AdobeUploadURL: "https://firefly-3p.ff.adobe.io/v2/storage/image", AdobeMaskURL: "https://di-imaging.ff.adobe.io/v1/masking/select-subject",
		AdobeEntityURL: "https://firefly-3p.ff.adobe.io/v2/entities", ImageDeliveryMode: "remote_url",
		GenerateTimeoutSeconds: 300, PollIntervalSeconds: 3, RetryEnabled: true, RetryMaxAttempts: 3,
		RetryBackoffSeconds: 1, RetryOnStatusCodes: []int{429, 451, 500, 502, 503, 504}, RetryOnErrorTypes: []string{"timeout", "connection", "proxy"},
		RateLimitCooldownSeconds: 60, RateLimitWaitSeconds: 180, NetworkRetrySeconds: 180, SubmitRateLimitWait: 60, SubmitNetworkRetry: 60, SubmitNetworkAttempts: 3, DownloadAttempts: 5, MemoryBudgetMB: 256, MaxRequestBodyMB: 208,
		GeneratedMaxSizeMB: 1024, GeneratedPruneSizeMB: 200, GeneratedTTLHours: 24,
		LogRetention: 5000, LogQueueSize: 4096, TokenRotationStrategy: "round_robin", GPTImageQuality: "low",
		GPTImageModelQualities: map[string]string{"gpt-image-2-high": "high", "gpt-image-2-higher": "high", "gpt-image-2-clarity": "low", "gpt-image-2-clarity-free": "low"},
		RefreshIntervalHours:   15, ShutdownGraceSeconds: 30,
	}
}

func (c *Config) Validate() error {
	if c.ListenAddr == "" {
		return errors.New("listen_addr is required")
	}
	if c.ImageDeliveryMode != "remote_url" && c.ImageDeliveryMode != "local_url" {
		return errors.New("image_delivery_mode must be remote_url or local_url")
	}
	if c.UseProxy {
		proxyURL, err := url.Parse(c.ProxyURL)
		if err != nil || proxyURL.Host == "" || (proxyURL.Scheme != "http" && proxyURL.Scheme != "https" && proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h") {
			return errors.New("proxy must be a valid http, https, socks5, or socks5h URL when use_proxy is true")
		}
	}
	if c.MemoryBudgetMB < 32 || c.MaxRequestBodyMB < 1 {
		return errors.New("memory and request body budgets are too small")
	}
	if c.GeneratedPruneSizeMB >= c.GeneratedMaxSizeMB {
		return errors.New("generated_prune_size_mb must be smaller than generated_max_size_mb")
	}
	if c.RetryMaxAttempts < 1 || c.RetryMaxAttempts > 10 || c.SubmitNetworkAttempts < 1 || c.SubmitNetworkAttempts > 10 || c.DownloadAttempts < 1 || c.DownloadAttempts > 10 {
		return errors.New("retry and download attempts must be between 1 and 10")
	}
	if c.RetryBackoffSeconds < 0 || c.RetryBackoffSeconds > 30 {
		return errors.New("retry_backoff_seconds must be between 0 and 30")
	}
	return nil
}

type Manager struct {
	path  string
	mu    sync.Mutex
	value atomic.Pointer[Config]
}

func Open(path string) (*Manager, error) {
	m := &Manager{path: path}
	cfg := Default()
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	applyEnv(&cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	m.value.Store(&cfg)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := m.Save(cfg); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func applyEnv(c *Config) {
	if v := os.Getenv("PORT"); v != "" {
		c.ListenAddr = ":" + v
	}
	if v := os.Getenv("ADOBE_PUBLIC_BASE_URL"); v != "" {
		c.PublicBaseURL = v
	}
	if v := os.Getenv("ADOBE_API_KEY"); v != "" {
		c.AdobeAPIKey = v
	}
	if v := os.Getenv("ADOBE2API_OPS_KEY"); v != "" {
		c.OpsKey = v
	}
	if v := os.Getenv("ADOBE2API_PROXY"); v != "" {
		c.ProxyURL = v
		c.UseProxy = true
	}
}

func (m *Manager) Get() Config  { return *m.value.Load() }
func (m *Manager) Path() string { return m.path }
func (m *Manager) Save(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := atomicJSON(m.path, cfg, 0600); err != nil {
		return err
	}
	copy := cfg
	m.value.Store(&copy)
	return nil
}

func atomicJSON(path string, value any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err = tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(b)
	}
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

func WriteAtomicJSON(path string, value any, mode os.FileMode) error {
	return atomicJSON(path, value, mode)
}
