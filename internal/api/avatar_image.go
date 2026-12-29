// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Turns an uploaded picture into the square JPEG of a profile picture, upright and without the metadata the camera wrote

package api

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	avatarSize      = 512
	avatarMaxPixels = 40_000_000
	avatarMaxSide   = 16384
)

var (
	errAvatarFormat = errors.New("not a JPEG, PNG or WebP picture")
	errAvatarPixels = errors.New("more pixels than a profile picture may have")
)

// Pictures with 16 bits per channel count twice, since the decoder needs twice the memory
func avatarFits(config image.Config) bool {
	if config.Width <= 0 || config.Height <= 0 || config.Width > avatarMaxSide || config.Height > avatarMaxSide {
		return false
	}
	pixels := int64(config.Width) * int64(config.Height)
	switch config.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		pixels *= 2
	}
	return pixels <= avatarMaxPixels
}

// The size is read before the pixels, so a small file that unpacks to a huge picture is refused without decoding it
func squareAvatar(data []byte) ([]byte, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png" && format != "webp") {
		return nil, errAvatarFormat
	}
	if !avatarFits(config) {
		return nil, errAvatarPixels
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errAvatarFormat
	}
	orientation := 1
	if format == "jpeg" {
		orientation = exifOrientation(data)
	}
	bounds := source.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	crop := image.Rect(0, 0, side, side).Add(bounds.Min).Add(image.Pt((bounds.Dx()-side)/2, (bounds.Dy()-side)/2))
	scaled := image.NewRGBA(image.Rect(0, 0, avatarSize, avatarSize))
	// JPEG has no transparency, so the transparent parts of a picture get a white ground
	draw.Draw(scaled, scaled.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.CatmullRom.Scale(scaled, scaled.Bounds(), source, crop, draw.Over, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, upright(scaled, orientation), &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Applies the EXIF orientation 2 to 8 to a square picture, so a photo taken with the phone on its side stands upright
func upright(square *image.RGBA, orientation int) *image.RGBA {
	if orientation < 2 || orientation > 8 {
		return square
	}
	n := square.Bounds().Dx()
	turned := image.NewRGBA(square.Bounds())
	for y := range n {
		for x := range n {
			tx, ty := x, y
			switch orientation {
			case 2:
				tx = n - 1 - x
			case 3:
				tx, ty = n-1-x, n-1-y
			case 4:
				ty = n - 1 - y
			case 5:
				tx, ty = y, x
			case 6:
				tx, ty = n-1-y, x
			case 7:
				tx, ty = n-1-y, n-1-x
			case 8:
				tx, ty = y, n-1-x
			}
			turned.SetRGBA(tx, ty, square.RGBAAt(x, y))
		}
	}
	return turned
}

// Reads tag 0x0112 from the first IFD of the Exif segment, and answers 1 for a picture that carries none
func exifOrientation(data []byte) int {
	reader := bytes.NewReader(data)
	var marker [2]byte
	if _, err := io.ReadFull(reader, marker[:]); err != nil || marker != [2]byte{0xFF, 0xD8} {
		return 1
	}
	for {
		var head [4]byte
		if _, err := io.ReadFull(reader, head[:]); err != nil || head[0] != 0xFF {
			return 1
		}
		length := int(binary.BigEndian.Uint16(head[2:])) - 2
		if head[1] == 0xDA || length < 0 {
			return 1
		}
		segment := make([]byte, length)
		if _, err := io.ReadFull(reader, segment); err != nil {
			return 1
		}
		if head[1] == 0xE1 && bytes.HasPrefix(segment, []byte("Exif\x00\x00")) {
			return tiffOrientation(segment[6:])
		}
	}
}

func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	offset := int(order.Uint32(tiff[4:8]))
	if offset < 8 || offset+2 > len(tiff) {
		return 1
	}
	entries := int(order.Uint16(tiff[offset:]))
	for i := range entries {
		entry := offset + 2 + i*12
		if entry+12 > len(tiff) {
			return 1
		}
		if order.Uint16(tiff[entry:]) == 0x0112 {
			if value := int(order.Uint16(tiff[entry+8:])); value >= 1 && value <= 8 {
				return value
			}
			return 1
		}
	}
	return 1
}
