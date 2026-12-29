// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The rules that decide whether thumbnails are regenerated, where a wrong one serves stale previews or re-decodes every film on every playback

package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

func TestFFmpegTrickplayBatchesPreserveTimeline(t *testing.T) {
	ffmpeg, ffprobe, input := os.Getenv("MATINEE_TEST_FFMPEG"), os.Getenv("MATINEE_TEST_FFPROBE"), os.Getenv("MATINEE_TEST_MEDIA")
	if ffmpeg == "" || ffprobe == "" || input == "" {
		t.Skip("requires FFmpeg, ffprobe and a media fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	info, err := Probe(ctx, ffprobe, input)
	if err != nil {
		t.Fatal(err)
	}
	if info.Duration <= trickplayBatchSeconds {
		t.Fatal("fixture must span multiple thumbnail batches")
	}
	base, reference := t.TempDir(), t.TempDir()
	started := time.Now()
	if generated, err := GenerateTrickplaySync(ctx, ffmpeg, base, "fixture", input, info.Duration, TrickplayInterval, ffmpegrun.Preview, nil, nil); err != nil || !generated {
		t.Fatalf("batch generation: %t, %v", generated, err)
	}
	t.Logf("Batched previews generated in %s for %.3f seconds of source media", time.Since(started), info.Duration)
	if err := ffmpegrun.Run(ctx, ffmpeg, []string{
		"-v", "error", "-threads", "1", "-filter_threads", "1", "-skip_frame", "nokey", "-i", input, "-an", "-sn",
		"-vf", fmt.Sprintf("fps=1/%d:start_time=0,scale=320:320:force_original_aspect_ratio=decrease:force_divisible_by=2", TrickplayInterval),
		"-c:v", "png", "-compression_level", "0", "-f", "image2", filepath.Join(reference, "%05d.png"),
	}, ffmpegrun.Analysis); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(reference)
	if err != nil {
		t.Fatal(err)
	}
	manifest, ready := TrickplayReady(base, "fixture", input)
	// Only the last batch may come up short, since the video can end before the container does
	planned := int(math.Ceil(info.Duration / TrickplayInterval))
	if !ready || manifest.Count > planned || manifest.Count < planned-trickplayBatchSeconds/TrickplayInterval {
		t.Fatalf("set holds %+v, want close to the %d cells the duration calls for", manifest, planned)
	}
	// The continuous pass is only a reference where keyframes come at least once per interval
	if manifest.Count > len(entries) {
		t.Skipf("the fixture's keyframes are further apart than %d s, so there is no reference to compare cells with", TrickplayInterval)
	}
	if manifest.Columns != trickplayColumns || manifest.Rows != trickplayRows || manifest.Width*manifest.Columns > 1600 {
		t.Fatalf("sheet geometry = %+v, want a 5x5 grid no wider than 1600 px", manifest)
	}
	perSheet := manifest.Columns * manifest.Rows
	var sheet image.Image
	for i := 0; i < manifest.Count; i++ {
		file, err := os.Open(filepath.Join(reference, entries[i].Name()))
		if err != nil {
			t.Fatal(err)
		}
		want, err := png.Decode(file)
		_ = file.Close()
		if err != nil {
			t.Fatal(err)
		}
		if i%perSheet == 0 {
			file, err := os.Open(manifest.SheetPath(base, "fixture", i/perSheet+1))
			if err != nil {
				t.Fatal(err)
			}
			sheet, err = jpeg.Decode(file)
			_ = file.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		var difference, samples float64
		cell := i % perSheet
		for y := 0; y < manifest.Height; y++ {
			for x := 0; x < manifest.Width; x++ {
				r, g, b, _ := want.At(x, y).RGBA()
				sr, sg, sb, _ := sheet.At(x+cell%manifest.Columns*manifest.Width, y+cell/manifest.Columns*manifest.Height).RGBA()
				difference += math.Abs(float64(r)-float64(sr))/257 + math.Abs(float64(g)-float64(sg))/257 + math.Abs(float64(b)-float64(sb))/257
				samples += 3
			}
		}
		if mean := difference / samples; mean > 12 {
			t.Fatalf("thumbnail %d differs from its timeline position, mean error %.2f", i+1, mean)
		}
	}
	files, err := os.ReadDir(TrickplayDir(base, "fixture"))
	if err != nil || len(files) != manifest.SheetCount()+1 {
		t.Fatalf("intermediate frames remain: %d files, %v", len(files), err)
	}
	t.Logf("All %d thumbnails match keyframe sampling in %d JPEG sheets", manifest.Count, manifest.SheetCount())
}

func TestTrickplayBatchesCountWhatWasProducedAndPublishOnlyCompleteSets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	for _, tc := range []struct {
		name      string
		duration  float64
		behaviour string
		wantCount int
		commands  string
	}{
		{"every batch is full", 120, "none", 12, "0.000 60.000 1\n60.000 60.000 7\n"},
		{"a short last batch is the end of the video", 120, "write 7 3", 9, "0.000 60.000 1\n60.000 60.000 7\n"},
		{"a last batch without a frame ends the set before it", 120, "write 7 0", 6, "0.000 60.000 1\n60.000 60.000 7\n"},
		{"a short middle batch repeats its last frame", 180, "write 7 4", 18, "0.000 60.000 1\n60.000 60.000 7\n120.000 60.000 13\n"},
		{"a file that yields no frame at all fails", 60, "write 1 0", 0, "0.000 60.000 1\n"},
		{"a decoder error fails", 120, "command", 0, "0.000 60.000 1\n60.000 60.000 7\n"},
		{"an unreadable frame fails", 120, "empty tile", 0, "0.000 60.000 1\n60.000 60.000 7\n"},
		{"a replaced source fails without a back-off", 120, "source changed", 0, "0.000 60.000 1\n60.000 60.000 7\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fails := tc.wantCount == 0
			base := t.TempDir()
			bin := filepath.Join(base, "ffmpeg")
			log := filepath.Join(base, "commands")
			input := writeSource(t, base, "source.mkv", 100)
			t.Setenv("TRICKPLAY_TEST_LOG", log)
			t.Setenv("TRICKPLAY_TEST_FAIL", tc.behaviour)
			script := `#!/bin/sh
start=0
length=0
number=1
frames=6
while [ "$#" -gt 0 ]; do
  case "$1" in
    -ss) start=$2; shift 2;;
    -t) length=$2; shift 2;;
    -start_number) number=$2; shift 2;;
    -frames:v) frames=$2; shift 2;;
    -i) input=$2; shift 2;;
    *) output=$1; shift;;
  esac
done
printf '%s %s %s\n' "$start" "$length" "$number" >> "$TRICKPLAY_TEST_LOG"
if [ "$TRICKPLAY_TEST_FAIL" = command ] && [ "$number" -gt 1 ]; then exit 1; fi
if [ "$TRICKPLAY_TEST_FAIL" = 'source changed' ] && [ "$number" -gt 1 ]; then printf changed >> "$input"; fi
set -- $TRICKPLAY_TEST_FAIL
if [ "$1" = write ] && [ "$number" -eq "$2" ]; then frames=$3; fi
end=$((number + frames))
while [ "$number" -lt "$end" ]; do
  file=$(printf "$output" "$number")
  if [ "$TRICKPLAY_TEST_FAIL" = 'empty tile' ] && [ "$number" -eq 7 ]; then
    : > "$file"
  else
    /bin/cp "$TRICKPLAY_TEST_PNG" "$file"
  fi
  number=$((number + 1))
done
`
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			reports := 0
			generated, err := GenerateTrickplaySync(t.Context(), bin, base, "film", input, tc.duration, TrickplayInterval, ffmpegrun.Preview, nil, func(int64) { reports++ })
			if (err != nil) != fails || generated == fails {
				t.Fatalf("generated=%t error=%v", generated, err)
			}
			if tc.behaviour == "command" && !strings.Contains(err.Error(), "trickplay batch at 60.000s:") {
				t.Fatalf("decoder failure does not identify the affected batch: %v", err)
			}
			if (reports == 1) == fails {
				t.Fatalf("a run that published %t reported %d sets", !fails, reports)
			}
			commands, err := os.ReadFile(log)
			if err != nil || string(commands) != tc.commands {
				t.Fatalf("unbounded or misnumbered generation: %q, %v", commands, err)
			}
			manifest, ready := TrickplayReady(base, "film", "")
			if ready == fails {
				t.Fatalf("manifest ready=%t", ready)
			}
			if ready && manifest.Count != tc.wantCount {
				t.Fatalf("thumbnail count=%d, want %d", manifest.Count, tc.wantCount)
			}
			if backedOff := trickplayFailedRecently(base, "film"); backedOff != (fails && tc.behaviour != "source changed") {
				t.Fatalf("content back-off = %t after %q", backedOff, tc.behaviour)
			}
			entries, err := os.ReadDir(TrickplayDir(base, "film"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			sheets := 0
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".png") || strings.HasSuffix(entry.Name(), ".tmp") {
					t.Fatalf("a finished run left %s behind", entry.Name())
				}
				if strings.HasSuffix(entry.Name(), ".jpg") {
					sheets++
				}
			}
			if want := (tc.wantCount + 24) / 25; sheets != want {
				t.Fatalf("%d sheets on disk, want %d", sheets, want)
			}
		})
	}
}

func TestTrickplayWaitsForAKnownDuration(t *testing.T) {
	for _, duration := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		generated, err := GenerateTrickplaySync(context.Background(), "does-not-exist", t.TempDir(), "film", "source", duration, TrickplayInterval, ffmpegrun.Preview, nil, nil)
		if generated || err != nil {
			t.Fatalf("unknown duration launched generation: %t, %v", generated, err)
		}
	}
}

func TestTrickplayClaimsBoundWaitingFiles(t *testing.T) {
	var releases []func()
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
	})
	for i := range maxPendingTrickplay {
		release, ok := claimTrickplay(fmt.Sprintf("pending-%d", i))
		if !ok {
			t.Fatalf("claim %d was refused before the limit", i)
		}
		releases = append(releases, release)
	}
	if release, ok := claimTrickplay("overflow"); ok {
		release()
		t.Fatal("trickplay admitted unbounded waiting files")
	}
	releases[0]()
	releases = releases[1:]
	release, ok := claimTrickplay("replacement")
	if !ok {
		t.Fatal("released claim did not become available")
	}
	releases = append(releases, release)
}

// The smallest manifest the reader accepts
func publishedManifest() TrickplayManifest {
	return TrickplayManifest{Interval: TrickplayInterval, Count: 1, Width: 320, Height: 180,
		Columns: trickplayColumns, Rows: trickplayRows, Published: time.Now().UnixNano()}
}

func writeManifest(t *testing.T, baseDir, fileID string, m TrickplayManifest) {
	t.Helper()
	dir := TrickplayDir(baseDir, fileID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeSource(t *testing.T, dir, name string, size int) string {
	t.Helper()
	fixture, err := filepath.Abs(filepath.Join("testdata", "trickplay.png"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRICKPLAY_TEST_PNG", fixture)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTrickplayReady(t *testing.T) {
	base := t.TempDir()
	src := writeSource(t, base, "movie.mkv", 100)
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	ready := TrickplayManifest{
		Interval: TrickplayInterval, Count: 10, Width: trickplayWidth, Height: 180, Columns: trickplayColumns, Rows: trickplayRows,
		Published: 1, SourceSize: info.Size(), SourceMTimeNano: info.ModTime().UnixNano(),
	}

	writeManifest(t, base, "id", ready)
	if _, ok := TrickplayReady(base, "id", src); !ok {
		t.Error("a complete manifest matching the source was not accepted")
	}

	// The read-only hot path passes no source and must not stat anything
	if _, ok := TrickplayReady(base, "id", ""); !ok {
		t.Error("the identity-free check rejected a complete manifest")
	}

	for name, broken := range map[string]func(*TrickplayManifest){
		"no grid":            func(m *TrickplayManifest) { m.Columns, m.Rows = 0, 0 },
		"no height":          func(m *TrickplayManifest) { m.Height = 0 },
		"no generation":      func(m *TrickplayManifest) { m.Published = 0 },
		"no source identity": func(m *TrickplayManifest) { m.SourceSize, m.SourceMTimeNano = 0, 0 },
		"another source":     func(m *TrickplayManifest) { m.SourceSize++ },
	} {
		incomplete := ready
		broken(&incomplete)
		writeManifest(t, base, "id", incomplete)
		if _, ok := TrickplayReady(base, "id", src); ok {
			t.Errorf("a manifest with %s was served", name)
		}
	}

	if _, ok := TrickplayReady(base, "missing", src); ok {
		t.Error("a file with no manifest reported ready")
	}
}

func TestTrickplayFailedRecently(t *testing.T) {
	base := t.TempDir()
	markTrickplayFailed(base, "id")
	if !trickplayFailedRecently(base, "id") {
		t.Fatal("a fresh failure marker was ignored")
	}

	// The marker expires, so a file fixed on disk gets another attempt
	marker := filepath.Join(TrickplayDir(base, "id"), "failed")
	old := time.Now().Add(-trickplayFailBackoff - time.Minute)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	if trickplayFailedRecently(base, "id") {
		t.Error("an expired failure marker still blocked generation")
	}
	if trickplayFailedRecently(base, "never-tried") {
		t.Error("a file that never failed reported a failure")
	}
}

func TestClaimTrickplay(t *testing.T) {
	release, ok := claimTrickplay("id")
	if !ok {
		t.Fatal("the first claim was refused")
	}
	if _, second := claimTrickplay("id"); second {
		t.Error("a second claim for the same file succeeded")
	}
	other, ok := claimTrickplay("other")
	if !ok {
		t.Fatal("a claim for a different file was refused")
	}
	other()
	release()
	again, ok := claimTrickplay("id")
	if !ok {
		t.Fatal("the file stayed claimed after its release")
	}
	again()
}

func TestTrickplayWanted(t *testing.T) {
	base := t.TempDir()
	src := writeSource(t, base, "movie.mkv", 10)
	if !trickplayWanted(base, "id", src, 120) {
		t.Error("a file with no thumbnails at all was not wanted")
	}
	if trickplayWanted("", "id", src, 120) || trickplayWanted(base, "", src, 120) || trickplayWanted(base, "id", "", 120) {
		t.Error("an incomplete argument set was accepted")
	}
	markTrickplayFailed(base, "id")
	if trickplayWanted(base, "id", src, 120) {
		t.Error("a file inside its failure back-off was still wanted")
	}
}

func TestRemoveTrickplaySetsSkipsARunningGeneration(t *testing.T) {
	base := t.TempDir()
	writeManifest(t, base, "idle", publishedManifest())
	writeManifest(t, base, "running", publishedManifest())
	release, ok := claimTrickplay("running")
	if !ok {
		t.Fatal("could not claim the running file")
	}
	defer release()

	if gone := RemoveTrickplaySets(base, []string{"idle", "running", "never-generated"}); fmt.Sprint(gone) != "[idle never-generated]" {
		t.Errorf("files left without a set = %v, want the idle one and the one that never had a set", gone)
	}
	if _, err := os.Stat(TrickplayDir(base, "idle")); !os.IsNotExist(err) {
		t.Errorf("the idle set is still there: %v", err)
	}
	if _, err := os.Stat(TrickplayDir(base, "running")); err != nil {
		t.Errorf("the set of a running generation was removed: %v", err)
	}
}

// Maintenance takes what nobody is served and what a run left behind, and nothing a run is working on
func TestCleanupRemovesDisabledOrphanedPartialAndStaleFailedSets(t *testing.T) {
	base := t.TempDir()
	longAgo := time.Now().Add(-48 * time.Hour)
	writeManifest(t, base, "kept", publishedManifest())
	writeManifest(t, base, "unwanted", publishedManifest())
	writeManifest(t, base, "claimed", publishedManifest())
	for name, marker := range map[string]string{"abandoned": "00001.webp", "fresh": "00001.webp", "failed-long-ago": "failed", "failed-today": "failed"} {
		dir := TrickplayDir(base, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, marker), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(TrickplayDir(base, "failed-long-ago"), "failed"), TrickplayDir(base, "abandoned")} {
		if err := os.Chtimes(path, longAgo, longAgo); err != nil {
			t.Fatal(err)
		}
	}
	release, ok := claimTrickplay("claimed")
	if !ok {
		t.Fatal("could not claim the running file")
	}
	defer release()

	removed := CleanupTrickplaySets(base, func(fileID string) bool { return fileID != "unwanted" && fileID != "claimed" })
	slices.Sort(removed)
	if fmt.Sprint(removed) != "[abandoned failed-long-ago unwanted]" {
		t.Errorf("removed %v, want the abandoned, the stale failed and the unwanted directory", removed)
	}
	for name, want := range map[string]bool{
		"kept": true, "claimed": true, "fresh": true, "failed-today": true,
		"unwanted": false, "abandoned": false, "failed-long-ago": false,
	} {
		_, err := os.Stat(TrickplayDir(base, name))
		if exists := err == nil; exists != want {
			t.Errorf("%s exists = %t, want %t", name, exists, want)
		}
	}
}

func TestTrickplayInventoryWalksOnlyUnknownPublishedSets(t *testing.T) {
	base := t.TempDir()
	writeManifest(t, base, "known", publishedManifest())
	writeManifest(t, base, "new", publishedManifest())
	if err := os.WriteFile(filepath.Join(TrickplayDir(base, "new"), "00001.jpg"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.Stat(filepath.Join(TrickplayDir(base, "new"), "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(TrickplayDir(base, "partial"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(TrickplayDir(base, "partial"), "00001.png"), make([]byte, 256), 0o644); err != nil {
		t.Fatal(err)
	}
	markTrickplayFailed(base, "failed")

	found, published, err := TrickplayInventory(base, func(fileID string) bool { return fileID == "known" })
	if err != nil {
		t.Fatal(err)
	}
	want := []TrickplaySetOnDisk{{FileID: "new", Bytes: 512 + manifest.Size(), PublishedAt: manifest.ModTime()}}
	if fmt.Sprint(found) != fmt.Sprint(want) {
		t.Errorf("found %+v, want %+v", found, want)
	}
	if len(published) != 2 || !published["known"] || !published["new"] {
		t.Errorf("published = %v, want the known and the new set", published)
	}
}

func TestTrickplayInventoryOfACacheNeverCreatedIsEmpty(t *testing.T) {
	found, published, err := TrickplayInventory(t.TempDir(), func(string) bool { return false })
	if err != nil || len(found) != 0 || len(published) != 0 {
		t.Fatalf("found=%v published=%v error=%v", found, published, err)
	}
}

// An unreadable cache reported as empty would drop every row of the index
func TestTrickplayInventoryDoesNotHideReadErrors(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "trickplay"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := TrickplayInventory(base, func(string) bool { return false }); err == nil {
		t.Fatal("unreadable cache was reported as empty")
	}
}

func TestTrickplayInventoryMeasurement(t *testing.T) {
	base := os.Getenv("MATINEE_TEST_TRICKPLAY_CACHE")
	if base == "" {
		t.Skip("set MATINEE_TEST_TRICKPLAY_CACHE to the cache parent for read-only inventory timing")
	}
	for _, known := range []bool{false, true} {
		started := time.Now()
		found, published, err := TrickplayInventory(base, func(string) bool { return known })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("inventory with known=%t: %d walked of %d published in %s", known, len(found), len(published), time.Since(started))
	}
}

func TestAPublishedSetIsReportedWithItsSizeOnceItsClaimIsReleased(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	base := t.TempDir()
	input := writeSource(t, base, "source.mkv", 100)
	bin := filepath.Join(base, "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nfor output do :; done\n/bin/cp \"$TRICKPLAY_TEST_PNG\" \"$(printf \"$output\" 1)\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	reports, reported, claimed := 0, int64(0), false
	published := func(bytes int64) {
		reports++
		reported = bytes
		release, ok := claimTrickplay("finished")
		claimed = !ok
		if ok {
			release()
		}
	}
	if generated, err := GenerateTrickplaySync(t.Context(), bin, base, "finished", input, 10, TrickplayInterval, ffmpegrun.Preview, nil, published); err != nil || !generated {
		t.Fatalf("generation=%t error=%v", generated, err)
	}
	size, err := trickplayDirBytes(TrickplayDir(base, "finished"))
	if err != nil {
		t.Fatal(err)
	}
	if reports != 1 || reported != size || size == 0 {
		t.Errorf("reported %d bytes in %d reports, want %d once", reported, reports, size)
	}
	if claimed {
		t.Error("the set was reported while its run still held the claim")
	}
	if generated, err := GenerateTrickplaySync(t.Context(), bin, base, "finished", input, 10, TrickplayInterval, ffmpegrun.Preview, nil, published); err != nil || generated || reports != 1 {
		t.Errorf("a set that was already ready reported again: generated=%t reports=%d error=%v", generated, reports, err)
	}
}

// Writes the six tiles of its batch and logs set and start number, and waits for the release file when the output path holds TRICKPLAY_TEST_BLOCK
const blockingTrickplayFFmpeg = `#!/bin/sh
number=1
frames=6
while [ "$#" -gt 0 ]; do
  case "$1" in
    -start_number) number=$2; shift 2;;
    -frames:v) frames=$2; shift 2;;
    -i|-ss|-t) shift 2;;
    *) output=$1; shift;;
  esac
done
printf '%s %s\n' "$(basename "$(dirname "$output")")" "$number" >> "$TRICKPLAY_TEST_LOG"
case "$output" in
  *"$TRICKPLAY_TEST_BLOCK"*)
    tries=0
    while [ ! -e "$TRICKPLAY_TEST_RELEASE" ] && [ "$tries" -lt 1000 ]; do sleep 0.01; tries=$((tries + 1)); done;;
esac
end=$((number + frames))
while [ "$number" -lt "$end" ]; do /bin/cp "$TRICKPLAY_TEST_PNG" "$(printf "$output" "$number")"; number=$((number + 1)); done
`

func blockingTrickplayFixture(t *testing.T, block string) (base, bin, input, log, release string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	base = t.TempDir()
	bin = filepath.Join(base, "ffmpeg")
	log = filepath.Join(base, "commands")
	release = filepath.Join(base, "release")
	input = writeSource(t, base, "source.mkv", 100)
	t.Setenv("TRICKPLAY_TEST_LOG", log)
	t.Setenv("TRICKPLAY_TEST_BLOCK", block)
	t.Setenv("TRICKPLAY_TEST_RELEASE", release)
	if err := os.WriteFile(bin, []byte(blockingTrickplayFFmpeg), 0o700); err != nil {
		t.Fatal(err)
	}
	renderGate.Open()
	return base, bin, input, log, release
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func logged(path, want string) func() bool {
	return func() bool {
		data, _ := os.ReadFile(path)
		return strings.Contains(string(data), want)
	}
}

// Somebody scrubbing a film must not wait for the sweep to finish a file of its own
func TestAViewersPreviewsDoNotWaitForBackgroundRuns(t *testing.T) {
	base, bin, input, log, release := blockingTrickplayFixture(t, "/sweep/")
	background := make(chan error, 1)
	go func() {
		_, err := GenerateTrickplaySync(t.Context(), bin, base, "sweep", input, 60, TrickplayInterval, ffmpegrun.Preview, nil, nil)
		background <- err
	}()
	waitUntil(t, "the background run to start", logged(log, "sweep 1"))

	if !EnsureTrickplay(t.Context(), bin, base, "watched", input, 60, TrickplayInterval, nil) {
		t.Fatal("the viewer's generation did not start")
	}
	waitUntil(t, "the viewer's previews while the background run still decodes", func() bool {
		_, ready := TrickplayReady(base, "watched", "")
		return ready
	})
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-background; err != nil {
		t.Fatal(err)
	}
}

func TestAViewerThatStopsWaitingFreesTheLane(t *testing.T) {
	base, bin, input, log, release := blockingTrickplayFixture(t, "/first/")
	if !EnsureTrickplay(t.Context(), bin, base, "first", input, 60, TrickplayInterval, nil) {
		t.Fatal("the first viewer's generation did not start")
	}
	waitUntil(t, "the first viewer to hold the lane", logged(log, "first 1"))

	leaving, leave := context.WithCancel(t.Context())
	if !EnsureTrickplay(leaving, bin, base, "left", input, 60, TrickplayInterval, nil) {
		t.Fatal("the second viewer's generation did not start")
	}
	leave()
	waitUntil(t, "the viewer who left to give up its claim", func() bool {
		release, ok := claimTrickplay("left")
		if ok {
			release()
		}
		return ok
	})

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the first viewer's previews", func() bool {
		_, ready := TrickplayReady(base, "first", "")
		return ready
	})
	if !EnsureTrickplay(t.Context(), bin, base, "next", input, 60, TrickplayInterval, nil) {
		t.Fatal("the next viewer's generation did not start")
	}
	waitUntil(t, "the next viewer's previews on the freed lane", func() bool {
		_, ready := TrickplayReady(base, "next", "")
		return ready
	})
	if _, ready := TrickplayReady(base, "left", ""); ready {
		t.Error("a viewer who left still got a generation")
	}
}

// Pausing for playback keeps what is done, so a sweep that waits through every evening still finishes its films
func TestAHeldBackgroundRunKeepsItsTilesAndResumes(t *testing.T) {
	base, bin, input, log, _ := blockingTrickplayFixture(t, "/never/")
	holding := make(chan struct{})
	resume := make(chan struct{})
	batches := 0
	hold := func(ctx context.Context) error {
		batches++
		if batches == 2 {
			close(holding)
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	result := make(chan error, 1)
	go func() {
		_, err := GenerateTrickplaySync(t.Context(), bin, base, "held", input, 180, TrickplayInterval, ffmpegrun.Preview, hold, nil)
		result <- err
	}()

	<-holding
	if _, ready := TrickplayReady(base, "held", ""); ready {
		t.Error("an incomplete sheet was published during the hold")
	}
	if data, _ := os.ReadFile(log); string(data) != "held 1\n" {
		t.Errorf("batches before the hold = %q", data)
	}
	close(resume)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(log); string(data) != "held 1\nheld 7\nheld 13\n" {
		t.Errorf("a resumed run repeated or skipped a batch: %q", data)
	}
	if manifest, ready := TrickplayReady(base, "held", ""); !ready || manifest.Count != 18 {
		t.Errorf("published %+v ready=%t, want 18 tiles", manifest, ready)
	}
}

func TestHoldTimeDoesNotCountAgainstTheBatchDeadline(t *testing.T) {
	base, bin, input, _, _ := blockingTrickplayFixture(t, "/never/")
	previous := trickplayBatchTimeout
	trickplayBatchTimeout = time.Second
	t.Cleanup(func() { trickplayBatchTimeout = previous })
	hold := func(context.Context) error {
		time.Sleep(1500 * time.Millisecond)
		return nil
	}
	if generated, err := GenerateTrickplaySync(t.Context(), bin, base, "patient", input, 60, TrickplayInterval, ffmpegrun.Preview, hold, nil); err != nil || !generated {
		t.Fatalf("generated=%t error=%v after a hold longer than the batch deadline", generated, err)
	}
}

func TestASourceReplacedDuringAHoldIsNotPublished(t *testing.T) {
	base, bin, input, log, _ := blockingTrickplayFixture(t, "/never/")
	batches := 0
	hold := func(context.Context) error {
		batches++
		if batches == 2 {
			return os.WriteFile(input, make([]byte, 200), 0o644)
		}
		return nil
	}
	_, err := GenerateTrickplaySync(t.Context(), bin, base, "replaced", input, 180, TrickplayInterval, ffmpegrun.Preview, hold, nil)
	if !errors.Is(err, errTrickplaySourceChanged) {
		t.Fatalf("error = %v, want the source change", err)
	}
	if data, _ := os.ReadFile(log); string(data) != "replaced 1\n" {
		t.Errorf("batches decoded from the replaced file: %q", data)
	}
	if _, ready := TrickplayReady(base, "replaced", ""); ready {
		t.Error("a set mixing two versions of the file was published")
	}
	if trickplayFailedRecently(base, "replaced") {
		t.Error("a replaced source earned the failure back-off")
	}
}

// The viewer's own generation takes the file over, so the sweep's copy must not linger or count as a failure
func TestAHandedOverRunLeavesNothingBehind(t *testing.T) {
	base, bin, input, _, _ := blockingTrickplayFixture(t, "/never/")
	batches := 0
	hold := func(context.Context) error {
		batches++
		if batches == 2 {
			return ErrTrickplayPreempted
		}
		return nil
	}
	_, err := GenerateTrickplaySync(t.Context(), bin, base, "handed", input, 180, TrickplayInterval, ffmpegrun.Preview, hold, nil)
	if !errors.Is(err, ErrTrickplayPreempted) {
		t.Fatalf("error = %v, want the handover", err)
	}
	if _, err := os.Stat(TrickplayDir(base, "handed")); !os.IsNotExist(err) {
		t.Errorf("the handed over run left its directory: %v", err)
	}
	if trickplayFailedRecently(base, "handed") {
		t.Error("handing a file to its viewer earned the failure back-off")
	}
}

func TestAClaimedFileIsReportedBusyNotDone(t *testing.T) {
	base := t.TempDir()
	input := writeSource(t, base, "source.mkv", 100)
	release, ok := claimTrickplay("taken")
	if !ok {
		t.Fatal("could not claim the file")
	}
	defer release()
	if generated, err := GenerateTrickplaySync(t.Context(), "does-not-exist", base, "taken", input, 60, TrickplayInterval, ffmpegrun.Preview, nil, nil); generated || !errors.Is(err, ErrTrickplayBusy) {
		t.Fatalf("generated=%t error=%v, want busy", generated, err)
	}
}
