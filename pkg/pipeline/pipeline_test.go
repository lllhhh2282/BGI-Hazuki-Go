package pipeline

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/bse"
)

func TestRunFullUnpackPipeline(t *testing.T) {
	dir := t.TempDir()
	arcPath := filepath.Join(dir, "data.arc")

	// Create a synthetic ARC containing one BGI audio file.
	audioName := "bgm.bw"
	audioData := makeBgiAudio([]byte("OggS fake audio"))
	if err := writeArc(arcPath, map[string][]byte{audioName: audioData}); err != nil {
		t.Fatalf("write arc: %v", err)
	}

	opts := Options{
		UnpackRoot:     filepath.Join(dir, "unpack"),
		DecodeCodepage: 932,
		EncodeCodepage: 932,
	}

	var logs []string
	var lastProgress Progress
	cb := Callbacks{
		OnLog: func(line string) { logs = append(logs, line) },
		OnProgress: func(p Progress) { lastProgress = p },
	}

	result, err := RunFullUnpackPipeline([]string{arcPath}, opts, cb)
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}

	if result.ArchiveCount != 1 {
		t.Fatalf("archive count: got %d, want 1", result.ArchiveCount)
	}
	if result.ExtractedCount != 1 {
		t.Fatalf("extracted count: got %d, want 1", result.ExtractedCount)
	}
	if result.ProcessedCount != 1 {
		t.Fatalf("processed count: got %d, want 1", result.ProcessedCount)
	}
	if result.ConvertedCount != 1 {
		t.Fatalf("converted count: got %d, want 1", result.ConvertedCount)
	}
	if result.SkippedCount != 0 {
		t.Fatalf("skipped count: got %d, want 0", result.SkippedCount)
	}
	if lastProgress.Completed != lastProgress.Total || lastProgress.Total == 0 {
		t.Fatalf("progress did not complete: %+v", lastProgress)
	}

	oggPath := filepath.Join(result.UnpackRoot, "data", audioName+".ogg")
	if _, err := os.Stat(oggPath); err != nil {
		t.Fatalf("expected ogg file %s: %v", oggPath, err)
	}
}

func TestRunFullUnpackPipelineMixedAssets(t *testing.T) {
	dir := t.TempDir()
	arcPath := buildBenchmarkArc(t)

	// Run with multiple workers and non-thread-safe callback slices to verify
	// callback serialization and full conversion correctness across asset types.
	opts := Options{
		UnpackRoot:     filepath.Join(dir, "out"),
		DecodeCodepage: 932,
		EncodeCodepage: 932,
		Workers:        8,
		PngCompression: PngFast,
	}

	var logs []string
	var lastProgress Progress
	cb := Callbacks{
		OnLog:      func(line string) { logs = append(logs, line) },
		OnProgress: func(p Progress) { lastProgress = p },
	}

	res, err := RunFullUnpackPipeline([]string{arcPath}, opts, cb)
	if err != nil {
		t.Fatalf("pipeline failed: %v", err)
	}
	if res.ArchiveCount != 1 || res.ExtractedCount != 48 || res.ProcessedCount != 48 || res.ConvertedCount != 40 || res.SkippedCount != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if lastProgress.Completed != lastProgress.Total || lastProgress.Total != 96 {
		t.Fatalf("unexpected final progress: %+v", lastProgress)
	}
	if len(logs) == 0 {
		t.Fatal("expected pipeline logs")
	}

	outDir := filepath.Join(res.UnpackRoot, "bench")
	// Verify CBG -> PNG (and no leftover raw CBG).
	if _, err := os.Stat(filepath.Join(outDir, "cg_01.cbg.png")); err != nil {
		t.Fatalf("expected BSE-wrapped CBG png: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "cg_01.cbg")); !os.IsNotExist(err) {
		t.Fatalf("raw CBG should not remain on disk")
	}
	// Verify DSC -> .hazuki.txt AND sibling raw script preserved for text apply.
	if _, err := os.Stat(filepath.Join(outDir, "scr_00.dsc.hazuki.txt")); err != nil {
		t.Fatalf("expected script project: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "scr_00.dsc")); err != nil {
		t.Fatalf("expected raw script preserved for text apply: %v", err)
	}
	// Verify BW -> .ogg and unknown raw preserved.
	if _, err := os.Stat(filepath.Join(outDir, "bgm_00.bw.ogg")); err != nil {
		t.Fatalf("expected ogg output: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "raw_00.dat")); err != nil {
		t.Fatalf("expected raw unknown file: %v", err)
	}
}

func TestRunFullUnpackPipelineLargeStreaming(t *testing.T) {
	dir := t.TempDir()
	// Create entries >= streamThreshold (4MB): plain raw video, BSE-wrapped raw,
	// plain BGI audio, and BSE-wrapped BGI audio across 2 archives.
	const bigSize = 4*1024*1024 + 1234

	rawVideo := make([]byte, bigSize)
	for i := range rawVideo {
		rawVideo[i] = byte((i * 17) & 0xFF)
	}
	bseRaw, err := bse.EncryptBse(rawVideo, 0x11223344)
	if err != nil {
		t.Fatalf("EncryptBse raw: %v", err)
	}

	oggPayload := make([]byte, bigSize)
	copy(oggPayload, "OggS")
	for i := 4; i < len(oggPayload); i++ {
		oggPayload[i] = byte((i * 29) & 0xFF)
	}
	bwPlain := makeBgiAudio(oggPayload)
	bwBse, err := bse.EncryptBse(bwPlain, 0x55667788)
	if err != nil {
		t.Fatalf("EncryptBse bw: %v", err)
	}

	arc1 := filepath.Join(dir, "video.arc")
	arc2 := filepath.Join(dir, "audio.arc")
	if err := writeArc(arc1, map[string][]byte{
		"movie.mpg":    rawVideo,
		"movie_bse.bin": bseRaw,
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeArc(arc2, map[string][]byte{
		"bgm_plain.bw": bwPlain,
		"bgm_bse.bw":   bwBse,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := RunFullUnpackPipeline([]string{arc1, arc2}, Options{
		UnpackRoot: filepath.Join(dir, "out"),
		Workers:    4,
	}, Callbacks{})
	if err != nil {
		t.Fatalf("pipeline failed: %v", err)
	}
	if res.ArchiveCount != 2 || res.ExtractedCount != 4 || res.ProcessedCount != 4 || res.ConvertedCount != 2 || res.SkippedCount != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}

	checkFile := func(rel string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(res.UnpackRoot, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("content mismatch for %s (got %d bytes, want %d bytes)", rel, len(got), len(want))
		}
	}
	checkFile(filepath.Join("video", "movie.mpg"), rawVideo)
	checkFile(filepath.Join("video", "movie_bse.bin"), rawVideo)
	checkFile(filepath.Join("audio", "bgm_plain.bw.ogg"), oggPayload)
	checkFile(filepath.Join("audio", "bgm_bse.bw.ogg"), oggPayload)
}

func TestRunFullUnpackPipelineNoInputs(t *testing.T) {
	_, err := RunFullUnpackPipeline([]string{}, Options{}, Callbacks{})
	if err == nil {
		t.Fatalf("expected error for empty inputs")
	}
}

func TestRunFullUnpackPipelineNoArcFiles(t *testing.T) {
	dir := t.TempDir()
	_, err := RunFullUnpackPipeline([]string{dir}, Options{}, Callbacks{})
	if err == nil {
		t.Fatalf("expected error when no arc files found")
	}
}

func makeBgiAudio(payload []byte) []byte {
	const headerSize uint32 = 12
	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.LittleEndian, headerSize)
	buf.WriteString("bw  ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

func writeArc(path string, files map[string][]byte) error {
	const headerSize = 16
	const entrySize = 128
	const nameSize = 96

	entryCount := uint32(len(files))

	buf := &bytes.Buffer{}
	buf.WriteString("BURIKO ARC20")
	_ = binary.Write(buf, binary.LittleEndian, entryCount)

	// Sort names for deterministic output.
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}

	offsets := make(map[string]uint32)
	sizes := make(map[string]uint32)
	curOffset := uint32(0)
	for _, name := range names {
		offsets[name] = curOffset
		sizes[name] = uint32(len(files[name]))
		curOffset += uint32(len(files[name]))
	}

	for _, name := range names {
		entry := make([]byte, entrySize)
		encoded, _, err := transform.Bytes(japanese.ShiftJIS.NewEncoder(), []byte(name))
		if err != nil {
			return err
		}
		copy(entry[:nameSize], encoded)
		binary.LittleEndian.PutUint32(entry[nameSize:nameSize+4], offsets[name])
		binary.LittleEndian.PutUint32(entry[nameSize+4:nameSize+8], sizes[name])
		buf.Write(entry)
	}

	for _, name := range names {
		buf.Write(files[name])
	}

	return os.WriteFile(path, buf.Bytes(), 0o644)
}
