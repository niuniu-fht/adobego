package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adobe2api/adobe2api-go/internal/adobe"
	"github.com/adobe2api/adobe2api-go/internal/scheduler"
	"github.com/adobe2api/adobe2api-go/internal/store"
	"github.com/go-chi/chi/v5"
)

type imageRequest struct {
	Model            string `json:"model"`
	Prompt           string `json:"prompt"`
	N                int    `json:"n"`
	Size             string `json:"size"`
	Quality          string `json:"quality"`
	ResponseFormat   string `json:"response_format"`
	OutputFormat     string `json:"output_format"`
	AspectRatio      string `json:"aspect_ratio"`
	OutputResolution string `json:"output_resolution"`
}

func (s *Server) generate(ctx context.Context, r *http.Request, req imageRequest, sources []scheduler.Source) ([]scheduler.Result, error) {
	return s.generateWithID(ctx, s.publicBase(r), s.requestID(), req, sources)
}
func (s *Server) generateWithBase(ctx context.Context, publicBase string, req imageRequest, sources []scheduler.Source) ([]scheduler.Result, error) {
	return s.generateWithID(ctx, publicBase, s.requestID(), req, sources)
}
func (s *Server) generateWithID(ctx context.Context, publicBase, id string, req imageRequest, sources []scheduler.Source) ([]scheduler.Result, error) {
	if s.scheduler.Drained() {
		return nil, &requestError{503, "service is draining", "server_error", ""}
	}
	if strings.TrimSpace(req.Prompt) == "" && req.Model != "gpt-image-2-clarity-free" {
		return nil, &requestError{400, "prompt is required", "invalid_request_error", "prompt"}
	}
	if req.N == 0 {
		req.N = 1
	}
	if req.N < 1 || req.N > 10 {
		return nil, &requestError{400, "n must be between 1 and 10", "invalid_request_error", "n"}
	}
	model := ResolveModel(req.Model, req.Size, req.Quality)
	if model.ID == "unsupported-video" {
		return nil, &requestError{400, "unsupported image model", "invalid_request_error", "model"}
	}
	if model.ID == "" {
		return nil, &requestError{400, "Invalid model: " + req.Model, "invalid_request_error", "model"}
	}
	if strings.TrimSpace(req.Quality) == "" {
		cfg := s.cfg.Get()
		req.Quality = cfg.GPTImageQuality
		if configured := strings.TrimSpace(cfg.GPTImageModelQualities[model.ID]); configured != "" {
			req.Quality = configured
		}
	}
	if req.AspectRatio != "" {
		model.Ratio = nearestRatio(req.AspectRatio)
	}
	if req.OutputResolution != "" {
		model.Resolution = strings.ToUpper(req.OutputResolution)
	}
	format := strings.ToLower(req.ResponseFormat)
	delivery := s.cfg.Get().ImageDeliveryMode
	if format == "b64_json" || format == "base64" {
		delivery = "b64_json"
	}
	if format == "url" && delivery != "local_url" {
		delivery = "remote_url"
	}
	results := make([]scheduler.Result, req.N)
	errs := make([]error, req.N)
	var wg sync.WaitGroup
	for i := 0; i < req.N; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = s.scheduler.Submit(ctx, scheduler.Request{ID: id, Index: i, Options: Options(model, req.Prompt, req.Size, req.Quality), Sources: sources, Delivery: delivery, PublicBaseURL: publicBase, GeneratedDir: s.generatedDir, Transparent: req.Model == "gpt-image-2-clarity", DirectMask: req.Model == "gpt-image-2-clarity-free"})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

type requestError struct {
	Status               int
	Message, Type, Param string
}

func (e *requestError) Error() string { return e.Message }
func writeGenerationError(w http.ResponseWriter, err error) {
	var re *requestError
	if errors.As(err, &re) {
		jsonResponse(w, re.Status, map[string]any{"error": map[string]any{"message": re.Message, "type": re.Type, "param": re.Param, "code": nil}})
		return
	}
	kind := adobe.KindOf(err)
	status := 502
	typ := "server_error"
	msg := err.Error()
	if kind == adobe.KindContentPolicy {
		status = 400
		typ = "invalid_request_error"
		msg = "Your request was rejected by the content policy."
	}
	if kind == adobe.KindRateLimit {
		status = 429
		typ = "rate_limit_error"
		msg = "Too many requests. Please try again later."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		status = 408
		typ = "timeout_error"
	}
	jsonResponse(w, status, map[string]any{"error": map[string]any{"message": msg, "type": typ, "param": nil, "code": string(kind)}})
}
func responseItems(results []scheduler.Result) []map[string]any {
	items := make([]map[string]any, len(results))
	for i, result := range results {
		if len(result.Bytes) > 0 {
			items[i] = map[string]any{"b64_json": base64.StdEncoding.EncodeToString(result.Bytes)}
		} else {
			items[i] = map[string]any{"url": result.URL}
		}
	}
	return items
}
func (s *Server) imagesGenerations(w http.ResponseWriter, r *http.Request) {
	var req imageRequest
	if !readJSON(w, r, s.cfg.Get().MaxRequestBodyMB<<20, &req) {
		return
	}
	s.annotateGeneration(r, req, "images.generations")
	release, err := s.reserveResponseMemory(req)
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	defer release()
	results, err := s.generate(r.Context(), r, req, nil)
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	annotateResults(r, results)
	jsonResponse(w, 200, map[string]any{"created": time.Now().Unix(), "data": responseItems(results)})
}

func (s *Server) reserveResponseMemory(req imageRequest) (func(), error) {
	format := strings.ToLower(req.ResponseFormat)
	transparent := req.Model == "gpt-image-2-clarity" || req.Model == "gpt-image-2-clarity-free"
	if format != "b64_json" && format != "base64" && !transparent {
		return func() {}, nil
	}
	n := req.N
	if n < 1 {
		n = 1
	}
	weight := int64(n) * 32 << 20
	if transparent {
		weight *= 2
	}
	if weight > s.memoryLimit {
		return nil, &requestError{429, "request exceeds image memory budget", "rate_limit_error", "n"}
	}
	return func() {}, nil
}

func writeUploadPart(dir string, index int, part *multipart.Part) (scheduler.Source, error) {
	declared, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
	name := filepath.Join(dir, fmt.Sprintf("reference-%d.img", index))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return scheduler.Source{}, err
	}
	n, err := io.Copy(f, io.LimitReader(part, (30<<20)+1))
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return scheduler.Source{}, err
	}
	if n > 30<<20 {
		return scheduler.Source{}, errors.New("image too large, max 30MB")
	}
	if n == 0 {
		return scheduler.Source{}, errors.New("image is empty")
	}
	file, err := os.Open(name)
	if err != nil {
		return scheduler.Source{}, err
	}
	header := make([]byte, 512)
	headerSize, readErr := file.Read(header)
	closeErr = file.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return scheduler.Source{}, readErr
	}
	if closeErr != nil {
		return scheduler.Source{}, closeErr
	}
	detected := http.DetectContentType(header[:headerSize])
	if detected != "image/png" && detected != "image/jpeg" && detected != "image/webp" {
		if declared == "image/png" || declared == "image/jpeg" || declared == "image/webp" {
			return scheduler.Source{}, fmt.Errorf("invalid or corrupt %s image", declared)
		}
		return scheduler.Source{}, fmt.Errorf("unsupported image MIME type: %s", detected)
	}
	return scheduler.Source{Path: name, MIME: detected, Size: n}, nil
}
func (s *Server) imagesEdits(w http.ResponseWriter, r *http.Request) {
	limit := s.cfg.Get().MaxRequestBodyMB << 20
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	reader, err := r.MultipartReader()
	if err != nil {
		writeGenerationError(w, &requestError{400, "multipart/form-data is required", "invalid_request_error", "image"})
		return
	}
	if err = os.MkdirAll(s.tempDir, 0750); err != nil {
		writeGenerationError(w, err)
		return
	}
	dir, err := os.MkdirTemp(s.tempDir, "edit-*")
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	defer os.RemoveAll(dir)
	req := imageRequest{}
	sources := []scheduler.Source{}
	var total int64
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeGenerationError(w, err)
			return
		}
		name := part.FormName()
		if name == "image" || name == "images" || name == "image[]" {
			if len(sources) >= 16 {
				writeGenerationError(w, &requestError{400, "at most 16 input images are supported", "invalid_request_error", "image"})
				return
			}
			source, err := writeUploadPart(dir, len(sources), part)
			if err != nil {
				writeGenerationError(w, &requestError{400, err.Error(), "invalid_request_error", "image"})
				return
			}
			total += source.Size
			if total > 200<<20 {
				writeGenerationError(w, &requestError{400, "total input image size is too large, max 200MB", "invalid_request_error", "image"})
				return
			}
			sources = append(sources, source)
			continue
		}
		valueBytes, err := io.ReadAll(io.LimitReader(part, 16<<10))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeGenerationError(w, &requestError{413, "request body is too large", "invalid_request_error", "image"})
				return
			}
			writeGenerationError(w, err)
			return
		}
		value := string(valueBytes)
		switch name {
		case "model":
			req.Model = value
		case "prompt":
			req.Prompt = value
		case "n":
			req.N, _ = strconv.Atoi(value)
		case "size":
			req.Size = value
		case "quality":
			req.Quality = value
		case "response_format":
			req.ResponseFormat = value
		case "output_format":
			req.OutputFormat = value
		case "aspect_ratio":
			req.AspectRatio = value
		case "output_resolution":
			req.OutputResolution = value
		}
	}
	if len(sources) == 0 {
		writeGenerationError(w, &requestError{400, "image is required", "invalid_request_error", "image"})
		return
	}
	s.annotateGeneration(r, req, "images.edits")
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
	jsonResponse(w, 200, map[string]any{"created": time.Now().Unix(), "data": responseItems(results)})
}

func extractChatPrompt(data map[string]any) string {
	if p, _ := data["prompt"].(string); strings.TrimSpace(p) != "" {
		return p
	}
	messages, _ := data["messages"].([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		m, ok := messages[i].(map[string]any)
		if !ok || m["role"] != "user" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			return c
		case []any:
			parts := []string{}
			for _, raw := range c {
				if part, ok := raw.(map[string]any); ok {
					if text, _ := part["text"].(string); text != "" {
						parts = append(parts, text)
					}
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}
func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	var data map[string]any
	if !readJSON(w, r, s.cfg.Get().MaxRequestBodyMB<<20, &data) {
		return
	}
	req := imageRequest{Prompt: extractChatPrompt(data)}
	req.Model, _ = data["model"].(string)
	req.Size, _ = data["size"].(string)
	s.annotateGeneration(r, req, "chat.completions")
	results, err := s.generate(r.Context(), r, req, nil)
	if err != nil {
		writeGenerationError(w, err)
		return
	}
	annotateResults(r, results)
	content := "![Generated Image](" + results[0].URL + ")"
	payload := map[string]any{
		"id": "chatcmpl-" + s.requestID(), "object": "chat.completion", "created": time.Now().Unix(), "model": first(req.Model, "gpt-image-2"),
		"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	}
	stream, _ := data["stream"].(bool)
	if !stream {
		jsonResponse(w, 200, payload)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := map[string]any{
		"id": payload["id"], "object": "chat.completion.chunk", "created": payload["created"], "model": payload["model"],
		"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"role": "assistant", "content": content}, "finish_reason": nil}},
	}
	b, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
func (s *Server) annotateGeneration(r *http.Request, req imageRequest, requestType string) {
	if meta := logContext(r); meta != nil {
		model := ResolveModel(req.Model, req.Size, req.Quality)
		if model.ID != "" && model.ID != "unsupported-video" {
			if req.AspectRatio != "" {
				model.Ratio = nearestRatio(req.AspectRatio)
			}
			if req.OutputResolution != "" {
				model.Resolution = strings.ToUpper(req.OutputResolution)
			}
			if strings.TrimSpace(req.Quality) == "" {
				cfg := s.cfg.Get()
				req.Quality = cfg.GPTImageQuality
				if configured := strings.TrimSpace(cfg.GPTImageModelQualities[model.ID]); configured != "" {
					req.Quality = configured
				}
			}
			effective := Options(model, req.Prompt, req.Size, req.Quality)
			req.Model = model.ID
			req.AspectRatio = effective.AspectRatio
			req.OutputResolution = effective.Resolution
		}
		if req.N == 0 {
			req.N = 1
		}
		if strings.TrimSpace(req.Size) == "" {
			req.Size = "auto"
		}
		if strings.TrimSpace(req.ResponseFormat) == "" {
			req.ResponseFormat = "url"
		}
		meta.Model = req.Model
		meta.Prompt = req.Prompt
		meta.RequestType = requestType
		params, _ := json.Marshal(map[string]any{"n": req.N, "size": req.Size, "quality": req.Quality, "response_format": req.ResponseFormat, "aspect_ratio": req.AspectRatio, "output_resolution": req.OutputResolution})
		meta.RequestParams = string(params)
	}
}
func annotateResults(r *http.Request, results []scheduler.Result) {
	if len(results) == 0 {
		return
	}
	if meta := logContext(r); meta != nil {
		meta.TokenID = results[0].TokenID
		if results[0].URL != "" {
			meta.PreviewURL = results[0].URL
			meta.PreviewKind = "image"
		}
	}
}

func (s *Server) nativeGenerate(w http.ResponseWriter, r *http.Request) {
	var req imageRequest
	if !readJSON(w, r, 2<<20, &req) {
		return
	}
	if req.AspectRatio == "" {
		req.AspectRatio = "16:9"
	}
	if req.OutputResolution == "" {
		req.OutputResolution = "2K"
	}
	id := s.requestID()
	base := s.publicBase(r)
	s.tasks.Put(store.Task{ID: id, Status: "queued", Progress: 0})
	go func() {
		s.tasks.Put(store.Task{ID: id, Status: "running", Progress: 5})
		results, err := s.generateWithID(context.Background(), base, id, req, nil)
		if err != nil {
			status := "failed"
			if errors.Is(err, context.Canceled) {
				status = "cancelled"
			}
			s.tasks.Put(store.Task{ID: id, Status: status, Error: err.Error()})
			return
		}
		s.tasks.Put(store.Task{ID: id, Status: "succeeded", Progress: 100, ImageURL: results[0].URL})
	}()
	jsonResponse(w, 200, map[string]any{"task_id": id, "status": "queued"})
}
func (s *Server) nativeTask(w http.ResponseWriter, r *http.Request) {
	task, ok := s.tasks.Get(chi.URLParam(r, "id"))
	if !ok {
		jsonResponse(w, 404, map[string]string{"detail": "task not found"})
		return
	}
	jsonResponse(w, 200, task)
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	rows := []map[string]any{}
	for _, model := range PublicModels() {
		rows = append(rows, map[string]any{"id": model.ID, "object": "model", "created": 0, "owned_by": "adobe2api"})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i]["id"].(string) < rows[j]["id"].(string) })
	jsonResponse(w, 200, map[string]any{"object": "list", "data": rows})
}
