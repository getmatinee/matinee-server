// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Downscaled variants of poster and backdrop artwork for /api/assets?w=

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	_ "image/png"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"
	// Registered for its header reader alone, so a WebP source still reports its width
	_ "golang.org/x/image/webp"
)

// Ascending, since other widths snap to the nearest member
var thumbWidths = []int{96, 160, 240, 320, 480, 960, 1280, 1920}

var thumbGen = struct {
	mu      sync.Mutex
	pending map[string]*sync.WaitGroup
}{pending: map[string]*sync.WaitGroup{}}

// Without a global bound a library jump forks one ffmpeg per uncached cover and pushes every generation past its deadline
var thumbSlots = make(chan struct{}, max(2, runtime.NumCPU()/2))

// Answers "" for unsupported widths and formats or when generation fails, and the caller then serves the original
func (s *Server) thumbnailFor(srcPath, widthParam string) string {
	requested, err := strconv.Atoi(strings.TrimSpace(widthParam))
	if err != nil {
		return ""
	}
	width := nearestThumbWidth(requested)
	if width == 0 {
		return ""
	}
	if !isArtworkFile(srcPath) {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(srcPath))
	info, err := os.Stat(srcPath)
	if err != nil || info.IsDir() {
		return ""
	}
	sourceWidth, model := sourceInfo(srcPath)
	// Upscaling a 185px cast portrait produces a bigger file than the source, so the original is the better answer
	if !needsResize(sourceWidth, width) {
		return ""
	}

	outExt := ".jpg"
	if ext == ".png" && hasAlphaChannel(model) {
		outExt = ".png"
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", srcPath, info.ModTime().UnixNano(), width))
	out := filepath.Join(s.config.MetadataCachePath, "thumbs", hex.EncodeToString(sum[:16])+outExt)
	gen := func() error {
		ctx, cancel := context.WithTimeout(s.bgCtx(), 15*time.Second)
		defer cancel()
		return transcode.RenderThumbnail(ctx, transcode.FFmpegBin, srcPath, out, width)
	}
	if runCachedGen(out, gen) {
		return out
	}
	return ""
}

// Snapping beats refusing, since a refusal hands a head unit the full 2000x3000 poster. Ties take the larger member
func nearestThumbWidth(requested int) int {
	if requested <= 0 {
		return 0
	}
	nearest := thumbWidths[0]
	for _, w := range thumbWidths {
		if abs(w-requested) <= abs(nearest-requested) {
			nearest = w
		}
	}
	return nearest
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// Unknown source widths, reported as zero, are rendered, since the alternative hands a client something possibly huge
func needsResize(sourceWidth, requested int) bool {
	return sourceWidth <= 0 || sourceWidth > requested
}

// Go maps truecolor PNG to RGBAModel or NRGBAModel by alpha, while a palette has to be read for transparent entries
func hasAlphaChannel(model color.Model) bool {
	switch model {
	case color.NRGBAModel, color.NRGBA64Model, color.NYCbCrAModel, color.AlphaModel, color.Alpha16Model:
		return true
	}
	if palette, ok := model.(color.Palette); ok {
		for _, entry := range palette {
			if _, _, _, a := entry.RGBA(); a < 0xffff {
				return true
			}
		}
	}
	return false
}

// Read from the header rather than by decoding the image, and zero width means the header was unreadable
func sourceInfo(srcPath string) (int, color.Model) {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, nil
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, nil
	}
	return cfg.Width, cfg.ColorModel
}

// Produces out via gen under single-flight and reports whether out exists afterwards
func runCachedGen(out string, gen func() error) bool {
	if _, err := os.Stat(out); err == nil {
		return true
	}
	thumbGen.mu.Lock()
	if wg, running := thumbGen.pending[out]; running {
		thumbGen.mu.Unlock()
		wg.Wait()
		_, err := os.Stat(out)
		return err == nil
	}
	wg := &sync.WaitGroup{}
	wg.Add(1)
	thumbGen.pending[out] = wg
	thumbGen.mu.Unlock()

	defer func() {
		thumbGen.mu.Lock()
		delete(thumbGen.pending, out)
		thumbGen.mu.Unlock()
		wg.Done()
	}()

	thumbSlots <- struct{}{}
	err := gen()
	<-thumbSlots
	if err != nil {
		return false
	}
	_, err = os.Stat(out)
	return err == nil
}
