package scheduler

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func pngImage(c color.NRGBA) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}
func TestApplyAlpha(t *testing.T) {
	original := pngImage(color.NRGBA{R: 255, A: 255})
	mask := pngImage(color.NRGBA{R: 128, G: 128, B: 128, A: 255})
	out, err := applyAlpha(original, mask)
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, a := img.At(0, 0).RGBA()
	if a < 30000 || a > 36000 {
		t.Fatalf("alpha=%d", a)
	}
}
