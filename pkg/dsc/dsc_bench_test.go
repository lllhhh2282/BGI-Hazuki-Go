package dsc

import (
	"path/filepath"
	"testing"
)

func buildLargeSyntheticCompiledScript(numDialogues int) []byte {
	header := append([]byte("BurikoCompiledScriptVer1.00"), 0x00)

	// Build a realistic text pool with repeated character names and Japanese dialogue.
	names := []string{"佐伯", "美咲", "主人公", "先生"}
	lines := []string{
		"こんにちは、今日はとてもいい天気ですね。",
		"放課後に部室で待っているから、忘れずに来てね。",
		"了解した。すぐに片付けて向かうよ。",
		"ところで明日のテスト勉強は進んでいるのか？",
	}

	var textPool []byte
	nameOffsets := make([]uint32, len(names))
	for i, n := range names {
		nameOffsets[i] = uint32(len(textPool))
		b, _ := EncodeScriptText(n, 932)
		textPool = append(textPool, b...)
		textPool = append(textPool, 0)
	}

	lineOffsets := make([]uint32, numDialogues)
	for i := 0; i < numDialogues; i++ {
		lineOffsets[i] = uint32(len(textPool))
		b, _ := EncodeScriptText(lines[i%len(lines)], 932)
		textPool = append(textPool, b...)
		textPool = append(textPool, 0)
	}

	// Build code section referencing name + text slots.
	code := make([]byte, 0, 4+numDialogues*20+4)
	code = append(code, 0, 0, 0, 0) // additional header length = 0

	type patch struct {
		pos        int
		textOffset uint32
	}
	var patches []patch
	for i := 0; i < numDialogues; i++ {
		// Name opcode + pointer
		code = append(code, 0x03, 0x00, 0x00, 0x00)
		patches = append(patches, patch{pos: len(code), textOffset: nameOffsets[i%len(nameOffsets)]})
		code = append(code, 0, 0, 0, 0)
		// Text opcode + pointer (at +8 from name pointer, TextPos=+4, NamePos=+12)
		code = append(code, 0x03, 0x00, 0x00, 0x00)
		patches = append(patches, patch{pos: len(code), textOffset: lineOffsets[i]})
		code = append(code, 0, 0, 0, 0)
		// Text function 0x140
		code = append(code, 0x40, 0x01, 0x00, 0x00)
	}
	code = append(code, 0x1B, 0x00, 0x00, 0x00)

	codeSize := uint32(len(code))
	for _, p := range patches {
		writeU32LE(code, p.pos, codeSize+p.textOffset)
	}

	compiled := make([]byte, 0, len(header)+len(code)+len(textPool))
	compiled = append(compiled, header...)
	compiled = append(compiled, code...)
	compiled = append(compiled, textPool...)
	return compiled
}

func BenchmarkDecodeDscToCompiled(b *testing.B) {
	compiled := buildLargeSyntheticCompiledScript(300)
	compressed, err := EncodeCompiledToDsc(compiled)
	if err != nil {
		b.Fatalf("EncodeCompiledToDsc: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := DecodeDscToCompiled(compressed)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) != len(compiled) {
			b.Fatal("length mismatch")
		}
	}
}

func BenchmarkExtractAndSaveTextProject(b *testing.B) {
	compiled := buildLargeSyntheticCompiledScript(300)
	outPath := filepath.Join(b.TempDir(), "script.hazuki.txt")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		layout, err := LoadScriptLayoutFromCompiled(compiled)
		if err != nil {
			b.Fatal(err)
		}
		proj, err := ExtractTextProjectFromLayout(layout, 932, 932)
		if err != nil {
			b.Fatal(err)
		}
		if err := SaveTextProject(proj, "script.dsc", outPath); err != nil {
			b.Fatal(err)
		}
	}
}
