package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	appconfig "github.com/adobe2api/adobe2api-go/internal/config"
)

type Token struct {
	ID                    string   `json:"id"`
	Value                 string   `json:"value"`
	Status                string   `json:"status"`
	Fails                 int      `json:"fails"`
	AddedAt               int64    `json:"added_at"`
	UpdatedAt             int64    `json:"updated_at"`
	ErrorUntil            int64    `json:"error_until"`
	Source                string   `json:"source,omitempty"`
	AutoRefresh           bool     `json:"auto_refresh,omitempty"`
	RefreshProfileID      string   `json:"refresh_profile_id,omitempty"`
	RefreshProfileName    string   `json:"refresh_profile_name,omitempty"`
	RefreshProfileEmail   string   `json:"refresh_profile_email,omitempty"`
	AccountID             string   `json:"account_id,omitempty"`
	CreditsTotal          *float64 `json:"credits_total,omitempty"`
	CreditsUsed           *float64 `json:"credits_used,omitempty"`
	CreditsAvailable      *float64 `json:"credits_available,omitempty"`
	CreditsAvailableUntil any      `json:"credits_available_until,omitempty"`
	CreditsUpdatedAt      int64    `json:"credits_updated_at,omitempty"`
	CreditsError          string   `json:"credits_error,omitempty"`
}

type runtimeToken struct {
	Active        int
	CooldownUntil time.Time
	LastError     string
	HalfOpen      bool
}
type Pool struct {
	path    string
	mu      sync.Mutex
	tokens  []Token
	runtime map[string]*runtimeToken
	rr      uint64
}

func OpenTokenPool(path string) (*Pool, error) {
	p := &Pool{path: path, runtime: make(map[string]*runtimeToken)}
	if data, err := os.ReadFile(path); err == nil {
		if err := jsonUnmarshal(data, &p.tokens); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for i := range p.tokens {
		normalizeToken(&p.tokens[i])
		p.runtime[p.tokens[i].ID] = &runtimeToken{}
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := p.saveLocked(); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func jsonUnmarshal(data []byte, value any) error { return json.Unmarshal(data, value) }

func normalizeToken(t *Token) {
	if t.ID == "" {
		t.ID = tokenID(t.Value)
	}
	if t.Status == "" {
		t.Status = "active"
	}
	if t.Source == "" {
		t.Source = "manual"
	}
}
func tokenID(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:12]
}
func (p *Pool) List() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]map[string]any, 0, len(p.tokens))
	now := time.Now()
	for _, t := range p.tokens {
		rt := p.runtime[t.ID]
		remaining := int64(0)
		active := 0
		lastError := ""
		if rt != nil {
			active = rt.Active
			lastError = rt.LastError
			if rt.CooldownUntil.After(now) {
				remaining = int64(time.Until(rt.CooldownUntil).Seconds()) + 1
			}
		}
		out = append(out, map[string]any{"id": t.ID, "value": t.Value, "status": t.Status, "fails": t.Fails, "added_at": t.AddedAt, "updated_at": t.UpdatedAt, "source": t.Source, "auto_refresh": t.AutoRefresh, "refresh_profile_id": t.RefreshProfileID, "refresh_profile_name": t.RefreshProfileName, "refresh_profile_email": t.RefreshProfileEmail, "account_id": t.AccountID, "credits_total": t.CreditsTotal, "credits_used": t.CreditsUsed, "credits_available": t.CreditsAvailable, "credits_available_until": t.CreditsAvailableUntil, "credits_updated_at": t.CreditsUpdatedAt, "credits_error": t.CreditsError, "active_jobs": active, "cooldown_remaining_seconds": remaining, "last_error": lastError})
	}
	return out
}

func (p *Pool) Get(id string) (Token, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, token := range p.tokens {
		if token.ID == id {
			return token, true
		}
	}
	return Token{}, false
}

func (p *Pool) Export(ids []string) []map[string]any {
	selected := map[string]bool{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			selected[id] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []map[string]any{}
	for _, token := range p.tokens {
		if len(selected) > 0 && !selected[token.ID] {
			continue
		}
		out = append(out, map[string]any{"id": token.ID, "token": token.Value, "status": token.Status, "source": token.Source, "auto_refresh": token.AutoRefresh, "refresh_profile_id": token.RefreshProfileID, "refresh_profile_name": token.RefreshProfileName, "refresh_profile_email": token.RefreshProfileEmail, "added_at": token.AddedAt})
	}
	return out
}

func (p *Pool) RemoveBatch(ids []string) (deleted, missing []string) {
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if err := p.Remove(id); err != nil {
			missing = append(missing, id)
		} else {
			deleted = append(deleted, id)
		}
	}
	return deleted, missing
}

func (p *Pool) ActiveIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := []string{}
	for _, token := range p.tokens {
		if token.Status == "active" {
			ids = append(ids, token.ID)
		}
	}
	return ids
}

func (p *Pool) SetCredits(id string, values map[string]any, creditErr error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.tokens {
		if p.tokens[i].ID != id {
			continue
		}
		p.tokens[i].CreditsUpdatedAt = time.Now().Unix()
		if creditErr != nil {
			p.tokens[i].CreditsError = creditErr.Error()
			return p.saveLocked()
		}
		p.tokens[i].CreditsTotal = numberPointer(values["total"])
		p.tokens[i].CreditsUsed = numberPointer(values["used"])
		p.tokens[i].CreditsAvailable = numberPointer(values["available"])
		p.tokens[i].CreditsAvailableUntil = values["available_until"]
		p.tokens[i].CreditsError = ""
		return p.saveLocked()
	}
	return os.ErrNotExist
}

func numberPointer(value any) *float64 {
	switch n := value.(type) {
	case float64:
		return &n
	case json.Number:
		if value, err := n.Float64(); err == nil {
			return &value
		}
	}
	return nil
}

func (p *Pool) Add(values ...string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	existing := map[string]bool{}
	for _, t := range p.tokens {
		existing[t.Value] = true
	}
	now := time.Now().Unix()
	added := 0
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" || existing[value] {
			continue
		}
		t := Token{ID: tokenID(value), Value: value, Status: "active", AddedAt: now, UpdatedAt: now, Source: "manual"}
		p.tokens = append(p.tokens, t)
		p.runtime[t.ID] = &runtimeToken{}
		existing[value] = true
		added++
	}
	if added > 0 {
		return added, p.saveLocked()
	}
	return 0, nil
}
func (p *Pool) UpsertAuto(profile RefreshProfile, value string) (Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().Unix()
	for i := range p.tokens {
		if p.tokens[i].RefreshProfileID == profile.ID {
			oldID := p.tokens[i].ID
			p.tokens[i].Value = value
			p.tokens[i].ID = tokenID(value)
			p.tokens[i].Status = "active"
			p.tokens[i].Fails = 0
			p.tokens[i].UpdatedAt = now
			p.tokens[i].Source = "auto_refresh"
			p.tokens[i].AutoRefresh = true
			p.tokens[i].RefreshProfileID = profile.ID
			p.tokens[i].RefreshProfileName = profile.Name
			p.tokens[i].RefreshProfileEmail = stringMapValue(profile.Account, "email")
			p.tokens[i].AccountID = stringMapValue(profile.Account, "user_id")
			if oldID != p.tokens[i].ID {
				delete(p.runtime, oldID)
				p.runtime[p.tokens[i].ID] = &runtimeToken{}
			}
			err := p.saveLocked()
			return p.tokens[i], err
		}
	}
	t := Token{ID: tokenID(value), Value: value, Status: "active", AddedAt: now, UpdatedAt: now, Source: "auto_refresh", AutoRefresh: true, RefreshProfileID: profile.ID, RefreshProfileName: profile.Name, RefreshProfileEmail: stringMapValue(profile.Account, "email"), AccountID: stringMapValue(profile.Account, "user_id")}
	p.tokens = append(p.tokens, t)
	p.runtime[t.ID] = &runtimeToken{}
	return t, p.saveLocked()
}

func (p *Pool) Remove(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := p.tokens[:0]
	found := false
	for _, t := range p.tokens {
		if t.ID == id {
			found = true
			delete(p.runtime, id)
			continue
		}
		next = append(next, t)
	}
	p.tokens = next
	if !found {
		return os.ErrNotExist
	}
	return p.saveLocked()
}
func (p *Pool) SetStatus(id, status string) error {
	if status != "active" && status != "disabled" && status != "invalid" && status != "exhausted" {
		return errors.New("invalid token status")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.tokens {
		if p.tokens[i].ID == id {
			p.tokens[i].Status = status
			p.tokens[i].UpdatedAt = time.Now().Unix()
			return p.saveLocked()
		}
	}
	return os.ErrNotExist
}

type Lease struct {
	pool  *Pool
	Token Token
	once  sync.Once
}

func (l *Lease) Release() { l.once.Do(func() { l.pool.release(l.Token.ID) }) }

func (p *Pool) Acquire(ctx context.Context, exclude map[string]bool, strategy string) (*Lease, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if lease := p.tryAcquire(exclude, strategy); lease != nil {
			return lease, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (p *Pool) tryAcquire(exclude map[string]bool, strategy string) *Lease {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	candidates := make([]int, 0, len(p.tokens))
	for i := range p.tokens {
		t := &p.tokens[i]
		if t.Status != "active" || exclude[t.ID] {
			continue
		}
		rt := p.runtime[t.ID]
		if rt == nil {
			rt = &runtimeToken{}
			p.runtime[t.ID] = rt
		}
		if rt.CooldownUntil.After(now) {
			continue
		}
		candidates = append(candidates, i)
	}
	if len(candidates) == 0 {
		return nil
	}
	pick := 0
	if strategy == "random" {
		pick = rand.IntN(len(candidates))
	} else {
		pick = int(p.rr % uint64(len(candidates)))
		p.rr++
	}
	token := p.tokens[candidates[pick]]
	p.runtime[token.ID].Active++
	return &Lease{pool: p, Token: token}
}
func (p *Pool) release(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rt := p.runtime[id]; rt != nil && rt.Active > 0 {
		rt.Active--
	}
}
func (p *Pool) Cooldown(id string, duration time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rt := p.runtime[id]; rt != nil {
		until := time.Now().Add(duration)
		if until.After(rt.CooldownUntil) {
			rt.CooldownUntil = until
		}
		rt.LastError = reason
	}
	for i := range p.tokens {
		if p.tokens[i].ID == id {
			p.tokens[i].Fails++
			p.tokens[i].UpdatedAt = time.Now().Unix()
		}
	}
	_ = p.saveLocked()
}
func (p *Pool) MarkInvalid(id, reason string)   { p.markStatus(id, "invalid", reason) }
func (p *Pool) MarkExhausted(id, reason string) { p.markStatus(id, "exhausted", reason) }
func (p *Pool) MarkSuccess(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rt := p.runtime[id]; rt != nil {
		rt.LastError = ""
		rt.CooldownUntil = time.Time{}
	}
	changed := false
	for i := range p.tokens {
		if p.tokens[i].ID == id {
			if p.tokens[i].Fails != 0 || p.tokens[i].Status != "active" {
				p.tokens[i].Fails = 0
				p.tokens[i].Status = "active"
				p.tokens[i].UpdatedAt = time.Now().Unix()
				changed = true
			}
		}
	}
	if changed {
		_ = p.saveLocked()
	}
}
func (p *Pool) markStatus(id, status, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rt := p.runtime[id]; rt != nil {
		rt.LastError = reason
	}
	for i := range p.tokens {
		if p.tokens[i].ID == id {
			p.tokens[i].Status = status
			p.tokens[i].UpdatedAt = time.Now().Unix()
		}
	}
	_ = p.saveLocked()
}
func (p *Pool) ClearCooldown(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id == "" {
		for _, rt := range p.runtime {
			rt.CooldownUntil = time.Time{}
		}
	} else if rt := p.runtime[id]; rt != nil {
		rt.CooldownUntil = time.Time{}
	}
}
func (p *Pool) Available() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	now := time.Now()
	for _, t := range p.tokens {
		if t.Status == "active" && !p.runtime[t.ID].CooldownUntil.After(now) {
			n++
		}
	}
	return n
}
func (p *Pool) Summary() map[string]any {
	items := p.List()
	counts := map[string]int{}
	activeJobs := 0
	cooling := 0
	for _, item := range items {
		counts[item["status"].(string)]++
		activeJobs += item["active_jobs"].(int)
		if item["cooldown_remaining_seconds"].(int64) > 0 {
			cooling++
		}
	}
	return map[string]any{"total": len(items), "available": p.Available(), "status_counts": counts, "active_jobs": activeJobs, "cooling_down": cooling, "concurrency_mode": "external"}
}
func (p *Pool) saveLocked() error {
	sort.SliceStable(p.tokens, func(i, j int) bool { return p.tokens[i].AddedAt < p.tokens[j].AddedAt })
	return appconfig.WriteAtomicJSON(p.path, p.tokens, 0600)
}
