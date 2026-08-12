package adobe

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strings"
)

func seed() int {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return int(binary.LittleEndian.Uint32(b[:]) % 1000000)
}

var sizes = map[string]map[string][2]int{"1K": {"1:1": {1024, 1024}, "16:9": {1360, 768}, "9:16": {768, 1360}, "4:3": {1152, 864}, "3:4": {864, 1152}, "3:2": {1248, 832}, "2:3": {832, 1248}}, "2K": {"1:1": {2048, 2048}, "16:9": {2752, 1536}, "9:16": {1536, 2752}, "4:3": {2048, 1536}, "3:4": {1536, 2048}, "3:2": {2496, 1664}, "2:3": {1664, 2496}}, "4K": {"1:1": {2880, 2880}, "16:9": {3840, 2160}, "9:16": {2160, 3840}, "4:3": {3264, 2448}, "3:4": {2448, 3264}, "3:2": {3504, 2336}, "2:3": {2336, 3504}}}

var gptSizes = map[string]map[string][2]int{
	"1K": {"1:1": {1024, 1024}, "5:4": {1120, 896}, "9:16": {720, 1280}, "21:9": {1456, 624}, "16:9": {1280, 720}, "4:3": {1152, 864}, "3:2": {1248, 832}, "4:5": {896, 1120}, "3:4": {864, 1152}, "2:3": {832, 1248}},
	"2K": {"1:1": {2048, 2048}, "5:4": {2240, 1792}, "9:16": {1440, 2560}, "21:9": {3024, 1296}, "16:9": {2560, 1440}, "4:3": {2304, 1728}, "3:2": {2496, 1664}, "4:5": {1792, 2240}, "3:4": {1728, 2304}, "2:3": {1664, 2496}},
	"4K": {"1:1": {2880, 2880}, "5:4": {3200, 2560}, "9:16": {2160, 3840}, "21:9": {3696, 1584}, "16:9": {3840, 2160}, "4:3": {3264, 2448}, "3:2": {3504, 2336}, "4:5": {2560, 3200}, "3:4": {2448, 3264}, "2:3": {2336, 3504}},
}

func BuildPayload(o GenerateOptions) map[string]any {
	ratio := o.AspectRatio
	if ratio == "" {
		ratio = "1:1"
	}
	res := strings.ToUpper(o.Resolution)
	if res == "" {
		res = "2K"
	}
	model := o.ModelID
	if model == "" {
		model = "gemini-flash"
	}
	version := o.ModelVersion
	if version == "" {
		version = "nano-banana-2"
	}
	s := o.Seed
	if s == 0 {
		s = seed()
	}
	refs := make([]map[string]string, 0, len(o.SourceImageIDs))
	usage := "general"
	if model == "gpt-image" {
		usage = "subject"
	}
	for _, id := range o.SourceImageIDs {
		refs = append(refs, map[string]string{"id": id, "usage": usage})
	}
	base := map[string]any{"modelId": model, "modelVersion": version, "n": 1, "prompt": o.Prompt, "seeds": []int{s}, "output": map[string]bool{"storeInputs": true}, "referenceBlobs": refs, "generationMetadata": map[string]string{"module": "text2image", "submodule": "ff-image-generate"}}
	if model == "gpt-image" {
		quality := strings.ToLower(o.Quality)
		level := 1
		if quality == "medium" {
			level = 3
		} else if quality == "high" {
			level = 5
		}
		requested := o.RequestedSize
		if requested == nil && ratio != "auto" {
			level := res
			if _, ok := gptSizes[level]; !ok {
				level = "2K"
			}
			if pair, ok := gptSizes[level][ratio]; ok {
				requested = map[string]int{"width": pair[0], "height": pair[1]}
				res = level
			}
		}
		size := "auto"
		if requested != nil {
			size = fmt.Sprintf("%dx%d", requested["width"], requested["height"])
		}
		base["modelSpecificPayload"] = map[string]string{"size": size}
		base["generationSettings"] = map[string]int{"detailLevel": level}
		if requested != nil {
			base["size"] = requested
			base["outputResolution"] = res
		}
		return base
	}
	pair, ok := sizes[res][ratio]
	if !ok {
		ratio = "16:9"
		pair = sizes[res][ratio]
	}
	base["size"] = map[string]int{"width": pair[0], "height": pair[1]}
	base["outputResolution"] = res
	base["groundSearch"] = false
	base["modelSpecificPayload"] = map[string]any{"aspectRatio": ratio, "imageSize": res, "parameters": map[string]bool{"addWatermark": false}}
	return base
}
