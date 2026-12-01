package ocr

import (
	"context"
	"image"
	"image/color"
	"image/draw"
)

// SelfTest reads a blank page with the embedded Tesseract, so its
// WebAssembly runs through wazero's compiler. See speech.SelfTest for why
// the release runs this on the signed macOS binary.
func SelfTest(ctx context.Context) error {
	img := image.NewGray(image.Rect(0, 0, 64, 64))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	_, err := Read(ctx, img, 300)
	return err
}
