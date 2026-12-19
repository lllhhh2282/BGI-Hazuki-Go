package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/bse"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/cbg"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/dsc"
)

func buildBenchmarkArc(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()

	// Build a synthetic 256x256 RGBA CBG v1 image.
	img := &cbg.RasterImage{
		Width:    256,
		Height:   256,
		HasAlpha: true,
		Pixels:   make([]uint8, 256*256*4),
	}
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			off := (y*256 + x) * 4
			img.Pixels[off+0] = byte((x + y) & 0xFF)
			img.Pixels[off+1] = byte((y * 2) & 0xFF)
			img.Pixels[off+2] = byte((x * 3) & 0xFF)
			if (x/16+y/16)%4 == 0 {
				img.Pixels[off+3] = 0x80
			} else {
				img.Pixels[off+3] = 0xFF
			}
		}
	}
	cbgPath := filepath.Join(dir, "sample.cbg")
	if err := cbg.EncodeCbg(img, cbgPath); err != nil {
		tb.Fatalf("EncodeCbg: %v", err)
	}
	cbgBytes, err := os.ReadFile(cbgPath)
	if err != nil {
		tb.Fatalf("ReadFile cbg: %v", err)
	}
	bseCbgBytes, err := bse.EncryptBse(cbgBytes, 0xCAFEBABE)
	if err != nil {
		tb.Fatalf("EncryptBse: %v", err)
	}

	// Build a synthetic DSC script.
	compiledScript := makeBenchCompiledScript(120)
	dscBytes, err := dsc.EncodeCompiledToDsc(compiledScript)
	if err != nil {
		tb.Fatalf("EncodeCompiledToDsc: %v", err)
	}

	// Build a synthetic BGI audio file (~128KB payload).
	oggPayload := make([]byte, 128*1024)
	copy(oggPayload, "OggS")
	for i := 4; i < len(oggPayload); i++ {
		oggPayload[i] = byte(i * 31)
	}
	bwBytes := makeBgiAudio(oggPayload)

	// Build an unknown blob (~64KB).
	unknownBytes := make([]byte, 64*1024)
	for i := range unknownBytes {
		unknownBytes[i] = byte(i)
	}

	files := make(map[string][]byte, 48)
	for i := 0; i < 16; i++ {
		if i%2 == 0 {
			files[fmt.Sprintf("cg_%02d.cbg", i)] = cbgBytes
		} else {
			files[fmt.Sprintf("cg_%02d.cbg", i)] = bseCbgBytes
		}
	}
	for i := 0; i < 16; i++ {
		files[fmt.Sprintf("scr_%02d.dsc", i)] = dscBytes
	}
	for i := 0; i < 8; i++ {
		files[fmt.Sprintf("bgm_%02d.bw", i)] = bwBytes
	}
	for i := 0; i < 8; i++ {
		files[fmt.Sprintf("raw_%02d.dat", i)] = unknownBytes
	}

	arcPath := filepath.Join(dir, "bench.arc")
	if err := writeArc(arcPath, files); err != nil {
		tb.Fatalf("writeArc: %v", err)
	}
	return arcPath
}

func makeBenchCompiledScript(numLines int) []byte {
	header := append([]byte("BurikoCompiledScriptVer1.00"), 0x00)
	var textPool []byte
	lineOffsets := make([]uint32, numLines)
	sample, _ := dsc.EncodeScriptText("こんにちは、これはベンチマーク用のテスト台詞です。", 932)
	for i := 0; i < numLines; i++ {
		lineOffsets[i] = uint32(len(textPool))
		textPool = append(textPool, sample...)
		textPool = append(textPool, 0)
	}
	code := make([]byte, 0, 4+numLines*12+4)
	code = append(code, 0, 0, 0, 0)
	ptrs := make([]int, numLines)
	for i := 0; i < numLines; i++ {
		code = append(code, 0x03, 0x00, 0x00, 0x00)
		ptrs[i] = len(code)
		code = append(code, 0, 0, 0, 0)
		code = append(code, 0x40, 0x01, 0x00, 0x00)
	}
	code = append(code, 0x1B, 0x00, 0x00, 0x00)
	codeSize := uint32(len(code))
	for i, pos := range ptrs {
		val := codeSize + lineOffsets[i]
		code[pos+0] = byte(val)
		code[pos+1] = byte(val >> 8)
		code[pos+2] = byte(val >> 16)
		code[pos+3] = byte(val >> 24)
	}
	out := make([]byte, 0, len(header)+len(code)+len(textPool))
	out = append(out, header...)
	out = append(out, code...)
	out = append(out, textPool...)
	return out
}

func BenchmarkRunFullUnpackPipeline(b *testing.B) {
	arcPath := buildBenchmarkArc(b)
	outRoot := filepath.Join(b.TempDir(), "unpack")
	opts := Options{
		UnpackRoot:     outRoot,
		DecodeCodepage: 932,
		EncodeCodepage: 932,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := RunFullUnpackPipeline([]string{arcPath}, opts, Callbacks{})
		if err != nil {
			b.Fatal(err)
		}
		if res.ConvertedCount != 40 {
			b.Fatalf("expected 40 converted, got %d", res.ConvertedCount)
		}
	}
}
