// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Reads and saves track lyrics without replacing sidecars owned or edited by the user

package metadata

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
)

const lyricsSidecarHeader = "[re:Matinee sha256:"

var lyricsSidecarMu sync.Mutex

func LyricsSidecarPath(trackPath string) string {
	return strings.TrimSuffix(trackPath, filepath.Ext(trackPath)) + ".lrc"
}

func ReadLyricsSidecar(trackPath string) string {
	file, err := os.Open(LyricsSidecarPath(trackPath))
	if err != nil {
		return ""
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, MaxLyricsBytes+256))
	if err != nil || len(raw) > MaxLyricsBytes+128 {
		return ""
	}
	text := strings.ReplaceAll(strings.TrimPrefix(string(raw), "\ufeff"), "\r\n", "\n")
	if strings.HasPrefix(text, lyricsSidecarHeader) {
		if end := strings.IndexByte(text[len(lyricsSidecarHeader):], '\n'); end >= 0 {
			text = text[len(lyricsSidecarHeader)+end+1:]
		}
	}
	text = strings.TrimSpace(text)
	if len(text) > MaxLyricsBytes {
		return ""
	}
	return text
}

// digest marks unchanged generated files. A user edit makes the sidecar their own
func WriteLyricsSidecar(trackPath, text string) error {
	lyricsSidecarMu.Lock()
	defer lyricsSidecarMu.Unlock()
	path := LyricsSidecarPath(trackPath)
	info, err := os.Lstat(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var current []byte
	if exists {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("lyrics file is not a regular file")
		}
		if info.Size() > MaxLyricsBytes+128 {
			return nil
		}
		current, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	}
	if exists {
		if !bytes.HasPrefix(current, []byte(lyricsSidecarHeader)) {
			return nil
		}
		end := bytes.IndexByte(current[len(lyricsSidecarHeader):], '\n')
		if end < 0 {
			return nil
		}
		end += len(lyricsSidecarHeader)
		body := current[end+1:]
		digest := fmt.Sprintf("%x]", sha256.Sum256(body))
		if string(current[len(lyricsSidecarHeader):end]) != digest {
			return nil
		}
	}
	text = NormalizeLyrics(text)
	if text == "" {
		if exists {
			return os.Remove(path)
		}
		return nil
	}
	if info, err := os.Stat(trackPath); err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("track is not a regular file")
	}
	body := []byte(text + "\n")
	output := fmt.Appendf(nil, "%s%x]\n%s", lyricsSidecarHeader, sha256.Sum256(body), body)
	if bytes.Equal(current, output) {
		return nil
	}
	if exists {
		return atomicfile.WriteFile(path, output, 0o644)
	}
	// Somebody may have put their own sidecar there since the check above, and theirs wins
	if err := atomicfile.WriteFileNoReplace(path, output, 0o644); !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// One kind of line ending and a cut on a rune boundary, so a sidecar reads back as the text it was written from
func NormalizeLyrics(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if len(text) > MaxLyricsBytes {
		text = strings.TrimSpace(strings.ToValidUTF8(text[:MaxLyricsBytes], ""))
	}
	return text
}
