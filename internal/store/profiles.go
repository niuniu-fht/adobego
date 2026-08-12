package store

import (
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
)

type RefreshEndpoint struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Form    map[string]string `json:"form"`
	Headers map[string]string `json:"headers"`
}
type RefreshProfile struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Enabled        bool              `json:"enabled"`
	ImportedAt     int64             `json:"imported_at"`
	Endpoint       RefreshEndpoint   `json:"endpoint"`
	FireflyHeaders map[string]string `json:"firefly_headers,omitempty"`
	Account        map[string]any    `json:"account,omitempty"`
	State          map[string]any    `json:"state,omitempty"`
}
type Profiles struct {
	path  string
	mu    sync.RWMutex
	items []RefreshProfile
}

func OpenProfiles(path string) (*Profiles, error) {
	p := &Profiles{path: path}
	if data, err := os.ReadFile(path); err == nil {
		if err := jsonUnmarshal(data, &p.items); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := appconfig.WriteAtomicJSON(path, p.items, 0600); err != nil {
			return nil, err
		}
	}
	return p, nil
}
func (p *Profiles) List(redact bool) []RefreshProfile {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]RefreshProfile, len(p.items))
	copy(out, p.items)
	if redact {
		for i := range out {
			headers := map[string]string{}
			for k, v := range out[i].Endpoint.Headers {
				if strings.EqualFold(k, "cookie") || strings.Contains(strings.ToLower(k), "auth") {
					headers[k] = "<redacted>"
				} else {
					headers[k] = v
				}
			}
			out[i].Endpoint.Headers = headers
		}
	}
	return out
}
func (p *Profiles) Put(profile RefreshProfile) error {
	_, err := p.Save(profile)
	return err
}
func (p *Profiles) Save(profile RefreshProfile) (RefreshProfile, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if profile.ID == "" {
		profile.ID = tokenID(profile.Name + time.Now().String())
	}
	if profile.Name == "" {
		profile.Name = profile.ID
	}
	if profile.ImportedAt == 0 {
		profile.ImportedAt = time.Now().Unix()
	}
	found := false
	for i := range p.items {
		if p.items[i].ID == profile.ID {
			p.items[i] = profile
			found = true
		}
	}
	if !found {
		p.items = append(p.items, profile)
	}
	return profile, appconfig.WriteAtomicJSON(p.path, p.items, 0600)
}
func (p *Profiles) Delete(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.items[:0]
	found := false
	for _, item := range p.items {
		if item.ID == id {
			found = true
			continue
		}
		out = append(out, item)
	}
	p.items = out
	if !found {
		return os.ErrNotExist
	}
	return appconfig.WriteAtomicJSON(p.path, p.items, 0600)
}
func (p *Profiles) SetEnabled(id string, enabled bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.items {
		if p.items[i].ID == id {
			p.items[i].Enabled = enabled
			return appconfig.WriteAtomicJSON(p.path, p.items, 0600)
		}
	}
	return os.ErrNotExist
}
func (p *Profiles) Get(id string) (RefreshProfile, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, item := range p.items {
		if item.ID == id {
			return item, true
		}
	}
	return RefreshProfile{}, false
}
func (p *Profiles) SetState(id string, state map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.items {
		if p.items[i].ID == id {
			p.items[i].State = state
			return appconfig.WriteAtomicJSON(p.path, p.items, 0600)
		}
	}
	return os.ErrNotExist
}

func (p *Profiles) SetAccount(id string, account map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.items {
		if p.items[i].ID == id {
			p.items[i].Account = account
			if name := strings.TrimSpace(stringMapValue(account, "display_name")); name != "" {
				p.items[i].Name = name
			} else if email := strings.TrimSpace(stringMapValue(account, "email")); email != "" {
				p.items[i].Name = email
			}
			return appconfig.WriteAtomicJSON(p.path, p.items, 0600)
		}
	}
	return os.ErrNotExist
}

func stringMapValue(values map[string]any, key string) string {
	if values == nil || values[key] == nil {
		return ""
	}
	if value, ok := values[key].(string); ok {
		return value
	}
	return ""
}

func (p *Profiles) Export(ids []string) []map[string]any {
	selected := map[string]bool{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			selected[id] = true
		}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := []map[string]any{}
	for _, profile := range p.items {
		if len(selected) > 0 && !selected[profile.ID] {
			continue
		}
		cookie := ""
		for key, value := range profile.Endpoint.Headers {
			if strings.EqualFold(key, "cookie") {
				cookie = value
				break
			}
		}
		item := map[string]any{"id": profile.ID, "name": profile.Name, "cookie": cookie}
		if len(profile.FireflyHeaders) > 0 {
			item["headers"] = profile.FireflyHeaders
			item["firefly_headers"] = profile.FireflyHeaders
		}
		if len(profile.Account) > 0 {
			item["account"] = profile.Account
		}
		out = append(out, item)
	}
	return out
}
