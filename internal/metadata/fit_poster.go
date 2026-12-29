// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Turns square or wide pictures into posters without cutting into them

package metadata

import (
	"bytes"
	"image"
	"image/color"
	stddraw "image/draw"
	"image/jpeg"
	_ "image/png"
	"os"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	posterWidth  = 600
	posterHeight = 900
	pixelsMax    = 64 << 20
)

// The picture sits whole in front of a dark blur of itself. One that already has the shape of a poster stays as it is
func FitPoster(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	header, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	if header.Width*3 <= header.Height*2*11/10 || header.Width*header.Height > pixelsMax {
		return path, nil
	}
	picture, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	bounds := picture.Bounds()
	side := bounds.Dy() * posterWidth / posterHeight
	middle := image.Rect(0, 0, side, bounds.Dy()).Add(bounds.Min).Add(image.Pt((bounds.Dx()-side)/2, 0))
	blur := image.NewRGBA(image.Rect(0, 0, 6, 9))
	draw.BiLinear.Scale(blur, blur.Bounds(), picture, middle, draw.Src, nil)
	poster := image.NewRGBA(image.Rect(0, 0, posterWidth, posterHeight))
	draw.CatmullRom.Scale(poster, poster.Bounds(), blur, blur.Bounds(), draw.Src, nil)
	stddraw.Draw(poster, poster.Bounds(), image.NewUniform(color.NRGBA{A: 110}), image.Point{}, stddraw.Over)
	height := bounds.Dy() * posterWidth / bounds.Dx()
	place := image.Rect(0, (posterHeight-height)/2, posterWidth, (posterHeight+height)/2)
	draw.CatmullRom.Scale(poster, place, picture, bounds, draw.Over, nil)

	var out bytes.Buffer
	if err := jpeg.Encode(&out, poster, &jpeg.Options{Quality: 90}); err != nil {
		return "", err
	}
	fitted := ImagePathWithExt(path, ".jpg")
	if err := atomicfile.WriteFile(fitted, out.Bytes(), 0o644); err != nil {
		return "", err
	}
	removeOtherImageExtensions(fitted)
	return fitted, nil
}
