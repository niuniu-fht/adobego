package gateway

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/adobe2api/adobe2api-go/internal/scheduler"
	"github.com/go-chi/chi/v5"
)

func normalizeGeminiModel(id string) string {
	id = strings.TrimPrefix(id, "models/")
	switch id {
	case "nano-banana-2", "nanobanana2", "nanobanna2":
		return "gemini-3.1-flash-image"
	case "nano-banana-pro", "nanobananapro", "nanobannapro":
		return "gemini-3-pro-image"
	}
	return id
}
func (s *Server) geminiModels(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, 200, map[string]any{"models": []any{geminiResource("gemini-3.1-flash-image"), geminiResource("gemini-3-pro-image")}})
}
func geminiResource(id string) map[string]any {
	return map[string]any{"name": "models/" + id, "version": "001", "displayName": id, "description": "Adobe compatible image generation model", "inputTokenLimit": 32768, "outputTokenLimit": 8192, "supportedGenerationMethods": []string{"generateContent", "streamGenerateContent"}}
}
func (s *Server) geminiModel(w http.ResponseWriter, r *http.Request) {
	id := normalizeGeminiModel(chi.URLParam(r, "model"))
	if id != "gemini-3.1-flash-image" && id != "gemini-3-pro-image" {
		jsonResponse(w, 404, map[string]any{"error": map[string]any{"code": 404, "message": "model not found", "status": "NOT_FOUND"}})
		return
	}
	jsonResponse(w, 200, geminiResource(id))
}
func pickMap(root map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		if v, ok := root[key].(map[string]any); ok {
			return v
		}
	}
	return map[string]any{}
}
func pickString(root map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := root[key].(string); ok {
			return v
		}
	}
	return ""
}
func parseGemini(data map[string]any, dir string) (string, string, string, []scheduler.Source, error) {
	contents, _ := data["contents"].([]any)
	texts := []string{}
	sources := []scheduler.Source{}
	var total int64
	for _, rawContent := range contents {
		content, ok := rawContent.(map[string]any)
		if !ok {
			continue
		}
		parts, _ := content["parts"].([]any)
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if text, _ := part["text"].(string); strings.TrimSpace(text) != "" {
				texts = append(texts, text)
			}
			inline := pickMap(part, "inlineData", "inline_data")
			encoded := pickString(inline, "data")
			if encoded == "" {
				continue
			}
			mime := pickString(inline, "mimeType", "mime_type")
			if mime == "" {
				mime = "image/jpeg"
			}
			if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" {
				return "", "", "", nil, fmt.Errorf("unsupported inline image MIME type: %s", mime)
			}
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return "", "", "", nil, errors.New("inline image is not valid base64")
			}
			if len(decoded) > 30<<20 {
				return "", "", "", nil, errors.New("inline image is too large, max 30MB")
			}
			if len(sources) >= 16 {
				return "", "", "", nil, errors.New("at most 16 input images are supported")
			}
			total += int64(len(decoded))
			if total > 200<<20 {
				return "", "", "", nil, errors.New("total input image size is too large, max 200MB")
			}
			name := filepath.Join(dir, fmt.Sprintf("reference-%d.img", len(sources)))
			if err = os.WriteFile(name, decoded, 0600); err != nil {
				return "", "", "", nil, err
			}
			sources = append(sources, scheduler.Source{Path: name, MIME: mime, Size: int64(len(decoded))})
		}
	}
	gen := pickMap(data, "generationConfig", "generation_config")
	imageCfg := pickMap(gen, "imageConfig", "image_config")
	responseImage := pickMap(pickMap(data, "responseFormat", "response_format"), "image")
	ratio := pickString(imageCfg, "aspectRatio", "aspect_ratio")
	if ratio == "" {
		ratio = pickString(responseImage, "aspectRatio", "aspect_ratio")
	}
	size := pickString(imageCfg, "imageSize", "image_size")
	if size == "" {
		size = pickString(responseImage, "imageSize", "image_size")
	}
	if size == "" {
		size = pickString(gen, "imageSize", "image_size")
	}
	if size == "" {
		size = "2K"
	}
	return strings.TrimSpace(strings.Join(texts, "\n")), ratio, strings.ToUpper(size), sources, nil
}
func (s *Server) geminiGenerateImpl(w http.ResponseWriter, r *http.Request, stream bool) {
	var data map[string]any
	if !readJSON(w, r, s.cfg.Get().MaxRequestBodyMB<<20, &data) {
		return
	}
	model := normalizeGeminiModel(chi.URLParam(r, "model"))
	if model != "gemini-3.1-flash-image" && model != "gemini-3-pro-image" {
		jsonResponse(w, 404, map[string]any{"error": map[string]any{"code": 404, "message": "model not found", "status": "NOT_FOUND"}})
		return
	}
	if err := os.MkdirAll(s.tempDir, 0750); err != nil {
		writeGenerationError(w, err)
		return
	}
	dir, err := os.MkdirTemp(s.tempDir, "gemini-*")
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	defer os.RemoveAll(dir)
	prompt, ratio, size, sources, err := parseGemini(data, dir)
	if err != nil {
		jsonResponse(w, 400, map[string]any{"error": map[string]any{"code": 400, "message": err.Error(), "status": "INVALID_ARGUMENT"}})
		return
	}
	req := imageRequest{Model: model, Prompt: prompt, N: 1, Size: size, AspectRatio: ratio, ResponseFormat: "b64_json"}
	s.annotateGeneration(r, req, "models.generateContent")
	release, err := s.reserveResponseMemory(req)
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	defer release()
	results, err := s.generate(r.Context(), r, req, sources)
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	annotateResults(r, results)
	parts := make([]any, len(results))
	for i, result := range results {
		parts[i] = map[string]any{"inlineData": map[string]string{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(result.Bytes)}}
	}
	payload := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": parts, "role": "model"}, "finishReason": "STOP", "index": 0}}, "usageMetadata": map[string]int{"promptTokenCount": 0, "candidatesTokenCount": 0, "totalTokenCount": 0}, "modelVersion": model, "responseId": s.requestID()}
	if !stream {
		jsonResponse(w, 200, payload)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(payload)
	fmt.Fprintf(w, "data: %s\n\n", b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
func (s *Server) geminiGenerate(w http.ResponseWriter, r *http.Request) {
	s.serviceAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.geminiGenerateImpl(w, r, false) })).ServeHTTP(w, r)
}
func (s *Server) geminiStream(w http.ResponseWriter, r *http.Request) {
	s.serviceAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.geminiGenerateImpl(w, r, true) })).ServeHTTP(w, r)
}
