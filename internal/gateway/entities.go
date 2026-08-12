package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/adobe2api/adobe2api-go/internal/store"
)

func entityID(data map[string]any) string {
	for _, key := range []string{"id", "urn", "entityId", "entityUrn"} {
		if value, _ := data[key].(string); value != "" {
			return value
		}
	}
	if nested, ok := data["entity"].(map[string]any); ok {
		return entityID(nested)
	}
	return ""
}
func entityUploadLink(data map[string]any) string {
	links, ok := data["uploadLinks"].(map[string]any)
	if !ok {
		return ""
	}
	rows, ok := links["http://ns.adobe.com/adobecloud/rel/component"].([]any)
	if !ok {
		return ""
	}
	for _, raw := range rows {
		if row, ok := raw.(map[string]any); ok {
			if href, _ := row["href"].(string); href != "" {
				return strings.Split(href, "{")[0]
			}
		}
	}
	return ""
}
func parseEntityImage(value any) ([]byte, string, error) {
	raw, ok := value.(string)
	if !ok || raw == "" {
		return nil, "", errors.New("entity image is empty")
	}
	mime := "image/png"
	if strings.HasPrefix(raw, "data:") {
		head, body, ok := strings.Cut(raw, ",")
		if !ok {
			return nil, "", errors.New("invalid data URL image")
		}
		raw = body
		if part := strings.TrimPrefix(strings.Split(head, ";")[0], "data:"); part != "" {
			mime = part
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, "", errors.New("invalid base64 image data")
	}
	if len(decoded) == 0 || len(decoded) > 10<<20 {
		return nil, "", errors.New("entity image must be between 1 byte and 10MB")
	}
	return decoded, mime, nil
}
func (s *Server) entityLease(ctx context.Context) (*store.Lease, error) {
	cfg := s.cfg.Get()
	return s.tokens.Acquire(ctx, nil, cfg.TokenRotationStrategy)
}

func (s *Server) createEntity(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, s.cfg.Get().MaxRequestBodyMB<<20, &body) {
		return
	}
	name, _ := body["name"].(string)
	if name == "" {
		name, _ = body["displayName"].(string)
	}
	kind, _ := body["type"].(string)
	if kind == "" {
		kind = "character"
	}
	if strings.TrimSpace(name) == "" {
		jsonResponse(w, 400, map[string]string{"detail": "name is required"})
		return
	}
	if kind != "character" && kind != "object" && kind != "location" {
		jsonResponse(w, 400, map[string]string{"detail": "type must be one of: character, object, location"})
		return
	}
	images, ok := body["images"].([]any)
	if !ok || len(images) < 1 || len(images) > 4 {
		jsonResponse(w, 400, map[string]string{"detail": "images must contain 1-4 items"})
		return
	}
	lease, err := s.entityLease(r.Context())
	if err != nil {
		jsonResponse(w, 503, map[string]string{"detail": "No active tokens available"})
		return
	}
	defer lease.Release()
	cfg := s.cfg.Get()
	description, _ := body["description"].(string)
	created, err := s.adobe.JSON(r.Context(), http.MethodPost, strings.TrimRight(cfg.AdobeEntityURL, "/")+"/", lease.Token.Value, map[string]any{"entityType": kind, "entityValue": map[string]any{"displayName": name, "description": description, "metaAttrs": nil}})
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	id := entityID(created)
	uploadBase := entityUploadLink(created)
	if id == "" || uploadBase == "" {
		jsonResponse(w, 502, map[string]string{"detail": "entity created but Adobe response lacks id or upload link"})
		return
	}
	components := []map[string]any{}
	for i, raw := range images {
		data, mime, err := parseEntityImage(raw)
		if err != nil {
			jsonResponse(w, 400, map[string]string{"detail": err.Error()})
			return
		}
		componentID := fmt.Sprintf("%s-%d", s.requestID(), i)
		separator := "?"
		if strings.Contains(uploadBase, "?") {
			separator = "&"
		}
		headers, err := s.adobe.PutBytes(r.Context(), uploadBase+separator+"component_id="+url.QueryEscape(componentID), lease.Token.Value, mime, data)
		if err != nil {
			writeGenerationError(w, err)
			return
		}
		component := map[string]any{"id": componentID, "type": mime, "length": len(data), "etag": headers["etag"], "version": headers["version"], "md5": headers["md5"]}
		entry := map[string]any{"component": component}
		if i == 0 {
			entry["is_primary"] = true
		}
		components = append(components, entry)
	}
	registerURL := strings.TrimRight(cfg.AdobeEntityURL, "/") + "/" + url.PathEscape(id) + "/base-resources/"
	if _, err = s.adobe.JSON(r.Context(), http.MethodPost, registerURL, lease.Token.Value, components); err != nil {
		writeGenerationError(w, err)
		return
	}
	record := map[string]any{"id": id, "name": name, "type": kind, "image_count": len(images), "account_id": lease.Token.AccountID}
	s.mu.Lock()
	s.entities[id] = record
	s.mu.Unlock()
	jsonResponse(w, 200, record)
}

func (s *Server) listEntities(w http.ResponseWriter, r *http.Request) {
	syncUpstream := r.URL.Query().Get("sync") == "true"
	if !syncUpstream {
		s.mu.Lock()
		items := make([]map[string]any, 0, len(s.entities))
		for _, item := range s.entities {
			items = append(items, item)
		}
		s.mu.Unlock()
		jsonResponse(w, 200, map[string]any{"entities": items})
		return
	}
	lease, err := s.entityLease(r.Context())
	if err != nil {
		jsonResponse(w, 503, map[string]string{"detail": "No active tokens available"})
		return
	}
	defer lease.Release()
	limit := r.URL.Query().Get("limit")
	if limit == "" {
		limit = "50"
	}
	data, err := s.adobe.JSON(r.Context(), http.MethodGet, strings.TrimRight(s.cfg.Get().AdobeEntityURL, "/")+"/?limit="+url.QueryEscape(limit), lease.Token.Value, nil)
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	jsonResponse(w, 200, data)
}

func (s *Server) deleteEntity(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/entities/")
	id, _ = url.PathUnescape(id)
	lease, err := s.entityLease(r.Context())
	if err != nil {
		jsonResponse(w, 503, map[string]string{"detail": "No active tokens available"})
		return
	}
	defer lease.Release()
	target := strings.TrimRight(s.cfg.Get().AdobeEntityURL, "/") + "/" + url.PathEscape(id) + "/"
	if _, err = s.adobe.JSON(r.Context(), http.MethodDelete, target, lease.Token.Value, nil); err != nil {
		writeGenerationError(w, err)
		return
	}
	s.mu.Lock()
	delete(s.entities, id)
	s.mu.Unlock()
	jsonResponse(w, 200, map[string]any{"deleted": true, "id": id})
}
