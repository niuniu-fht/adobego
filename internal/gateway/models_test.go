package gateway

import "testing"

func TestVideoModelsAreRejected(t *testing.T) {
	if ResolveModel("firefly-sora2-4s-16x9", "", "").ID != "unsupported-video" {
		t.Fatal("video accepted")
	}
}
func TestOpenAISizeNormalizes(t *testing.T) {
	m := ResolveModel("gpt-image-2", "2560x1440", "")
	o := Options(m, "draw", "2560x1440", "high")
	if o.AspectRatio != "16:9" || o.Resolution != "2K" {
		t.Fatalf("options=%+v", o)
	}
}

func TestOpenAIOmittedSizeStaysAuto(t *testing.T) {
	m := ResolveModel("gpt-image-2", "", "")
	o := Options(m, "draw", "", "low")
	if o.AspectRatio != "auto" || o.Resolution != "auto" || o.RequestedSize != nil {
		t.Fatalf("options=%+v", o)
	}
}

func TestConfiguredQualityCanBeAppliedByModel(t *testing.T) {
	m := ResolveModel("gpt-image-2-high", "", "")
	if m.ID != "gpt-image-2-high" {
		t.Fatalf("model=%+v", m)
	}
	if got := Options(m, "draw", "", "high"); got.Quality != "high" {
		t.Fatalf("options=%+v", got)
	}
}
