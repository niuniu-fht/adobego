package gateway

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/adobe2api/adobe2api-go/internal/adobe"
)

type Model struct {
	ID         string `json:"id"`
	UpstreamID string `json:"-"`
	Version    string `json:"-"`
	Resolution string `json:"-"`
	Ratio      string `json:"-"`
}

var sizeRE = regexp.MustCompile(`^(\d+)x(\d+)$`)
var models = buildModels()

func buildModels() map[string]Model {
	m := map[string]Model{}
	ratios := []string{"1x1", "16x9", "9x16", "4x3", "3x4"}
	for _, res := range []string{"1k", "2k", "4k"} {
		for _, ratio := range ratios {
			id := "firefly-nano-banana-" + res + "-" + ratio
			m[id] = Model{id, "gemini-flash", "nano-banana-2", strings.ToUpper(res), strings.ReplaceAll(ratio, "x", ":")}
			id2 := "firefly-nano-banana2-" + res + "-" + ratio
			m[id2] = Model{id2, "gemini-flash", "nano-banana-3", strings.ToUpper(res), strings.ReplaceAll(ratio, "x", ":")}
			pro := "firefly-nano-banana-pro-" + res + "-" + ratio
			m[pro] = Model{pro, "gemini-pro", "nano-banana-pro", strings.ToUpper(res), strings.ReplaceAll(ratio, "x", ":")}
		}
	}
	return m
}
func PublicModels() []Model {
	out := make([]Model, 0, len(models)+8)
	for _, m := range models {
		out = append(out, m)
	}
	for _, id := range []string{"gpt-image-1.5", "gpt-image-2", "gpt-image-2-high", "gpt-image-2-higher", "gpt-image-2-clarity", "gpt-image-2-clarity-free", "gemini-3.1-flash-image", "gemini-3-pro-image"} {
		out = append(out, ResolveModel(id, "", ""))
	}
	return out
}
func isVideo(id string) bool {
	id = strings.ToLower(id)
	return strings.HasPrefix(id, "firefly-sora") || strings.HasPrefix(id, "firefly-veo") || strings.HasPrefix(id, "firefly-kling")
}
func ResolveModel(id, size, quality string) Model {
	id = strings.TrimSpace(id)
	if isVideo(id) {
		return Model{ID: "unsupported-video"}
	}
	if m, ok := models[id]; ok {
		return m
	}
	switch id {
	case "", "gpt-image-2", "gpt-image-2-high", "gpt-image-2-higher", "gpt-image-2-clarity", "gpt-image-2-clarity-free":
		ratio, res, _ := parseSize(size)
		return Model{first(id, "gpt-image-2"), "gpt-image", "2", res, ratio}
	case "gpt-image-1.5":
		ratio, res, _ := parseSize(size)
		return Model{id, "gpt-image", "1.5", res, ratio}
	case "gemini-3.1-flash-image", "nano-banana-2":
		ratio, res, _ := parseSize(size)
		return Model{"gemini-3.1-flash-image", "gemini-flash", "nano-banana-2", res, ratio}
	case "gemini-3-pro-image", "nano-banana-pro":
		ratio, res, _ := parseSize(size)
		return Model{"gemini-3-pro-image", "gemini-pro", "nano-banana-pro", res, ratio}
	default:
		return Model{ID: ""}
	}
}
func first(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

var supported = []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3", "5:4", "4:5", "21:9"}

func parseSize(raw string) (string, string, map[string]int) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || raw == "auto" {
		return "auto", "auto", nil
	}
	if strings.Contains(raw, ":") {
		return nearestRatio(raw), "2K", nil
	}
	m := sizeRE.FindStringSubmatch(raw)
	if m == nil {
		return "auto", "2K", nil
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	res := "1K"
	if max(w, h) > 1280 {
		res = "2K"
	}
	if max(w, h) > 2560 {
		res = "4K"
	}
	return nearest(w, h), res, map[string]int{"width": w, "height": h}
}
func nearestRatio(raw string) string {
	parts := strings.Split(raw, ":")
	if len(parts) != 2 {
		return "auto"
	}
	w, _ := strconv.Atoi(parts[0])
	h, _ := strconv.Atoi(parts[1])
	return nearest(w, h)
}
func nearest(w, h int) string {
	if w <= 0 || h <= 0 {
		return "auto"
	}
	target := float64(w) / float64(h)
	best := "1:1"
	distance := math.MaxFloat64
	for _, r := range supported {
		var a, b int
		fmt.Sscanf(r, "%d:%d", &a, &b)
		d := math.Abs(math.Log(target / (float64(a) / float64(b))))
		if d < distance {
			best = r
			distance = d
		}
	}
	return best
}
func Options(m Model, prompt, size, quality string) adobe.GenerateOptions {
	ratio, res, requested := parseSize(size)
	if m.Ratio != "" {
		ratio = m.Ratio
	}
	if m.Resolution != "" {
		res = m.Resolution
	}
	return adobe.GenerateOptions{Prompt: prompt, AspectRatio: ratio, Resolution: res, ModelID: m.UpstreamID, ModelVersion: m.Version, Quality: quality, RequestedSize: requested}
}
