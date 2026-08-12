package adobe

import "testing"

func TestBuildGPTPayload(t *testing.T) {
	p := BuildPayload(GenerateOptions{Prompt: "draw", AspectRatio: "16:9", Resolution: "2K", ModelID: "gpt-image", ModelVersion: "2", Quality: "high", RequestedSize: map[string]int{"width": 2560, "height": 1440}})
	if p["modelId"] != "gpt-image" {
		t.Fatalf("model=%v", p["modelId"])
	}
	settings := p["generationSettings"].(map[string]int)
	if settings["detailLevel"] != 5 {
		t.Fatalf("detail=%v", settings)
	}
	specific := p["modelSpecificPayload"].(map[string]string)
	if specific["size"] != "2560x1440" {
		t.Fatalf("size=%v", specific)
	}
	size := p["size"].(map[string]int)
	if size["width"] != 2560 || size["height"] != 1440 || p["outputResolution"] != "2K" {
		t.Fatalf("normalized size=%v resolution=%v", size, p["outputResolution"])
	}
}

func TestBuildGPTPayloadKeepsAutoWhenSizeIsOmitted(t *testing.T) {
	p := BuildPayload(GenerateOptions{Prompt: "draw", AspectRatio: "auto", Resolution: "auto", ModelID: "gpt-image", ModelVersion: "2"})
	if p["modelSpecificPayload"].(map[string]string)["size"] != "auto" {
		t.Fatalf("specific=%v", p["modelSpecificPayload"])
	}
	if _, ok := p["size"]; ok {
		t.Fatalf("auto payload unexpectedly has size: %v", p)
	}
	if _, ok := p["outputResolution"]; ok {
		t.Fatalf("auto payload unexpectedly has outputResolution: %v", p)
	}
}

func TestBuildGPTPayloadDerivesPixelsFromExplicitRatio(t *testing.T) {
	p := BuildPayload(GenerateOptions{Prompt: "draw", AspectRatio: "9:16", Resolution: "4K", ModelID: "gpt-image", ModelVersion: "2"})
	size := p["size"].(map[string]int)
	if size["width"] != 2160 || size["height"] != 3840 || p["outputResolution"] != "4K" {
		t.Fatalf("payload=%v", p)
	}
}
func TestBuildGeminiPayload(t *testing.T) {
	p := BuildPayload(GenerateOptions{Prompt: "draw", AspectRatio: "9:16", Resolution: "4K", ModelID: "gemini-flash", ModelVersion: "nano-banana-2"})
	size := p["size"].(map[string]int)
	if size["width"] >= size["height"] {
		t.Fatalf("size=%v", size)
	}
	specific := p["modelSpecificPayload"].(map[string]any)
	if specific["aspectRatio"] != "9:16" || specific["imageSize"] != "4K" {
		t.Fatalf("specific=%v", specific)
	}
}
