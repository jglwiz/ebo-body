package media

import (
	"bytes"
	"image"
	"image/jpeg"
	"math"
)

// StallMADThreshold is the conservative mean absolute luma difference threshold (0..255)
// calibrated on real EBO SE frames (stationary noise ~2.5 vs real movement >20).
const StallMADThreshold = 4.5

// ComputeFrameMAD compares two JPEG images on a 64x36 downsampled luma grid and
// returns the mean absolute luminance difference in [0, 255].
func ComputeFrameMAD(jpgA, jpgB []byte) (float64, error) {
	imgA, err := jpeg.Decode(bytes.NewReader(jpgA))
	if err != nil {
		return 0, err
	}
	imgB, err := jpeg.Decode(bytes.NewReader(jpgB))
	if err != nil {
		return 0, err
	}
	grid := func(img image.Image) [64 * 36]float64 {
		var out [64 * 36]float64
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		if w <= 0 || h <= 0 {
			return out
		}
		for gy := 0; gy < 36; gy++ {
			y := b.Min.Y + (gy*h)/36
			for gx := 0; gx < 64; gx++ {
				x := b.Min.X + (gx*w)/64
				r, g, bl, _ := img.At(x, y).RGBA()
				out[gy*64+gx] = 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(bl>>8)
			}
		}
		return out
	}
	gA := grid(imgA)
	gB := grid(imgB)
	var sum float64
	for i := range gA {
		sum += math.Abs(gA[i] - gB[i])
	}
	return math.Round((sum/float64(len(gA)))*100) / 100, nil
}
