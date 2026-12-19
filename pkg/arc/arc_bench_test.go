package arc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func makeBenchArcFile(tb testing.TB, numEntries, entryPayloadSize int) string {
	tb.Helper()
	entries := make([]Entry, numEntries)
	payloads := make([][]byte, numEntries)
	var offset uint32
	for i := 0; i < numEntries; i++ {
		p := make([]byte, entryPayloadSize)
		for j := range p {
			p[j] = byte(i + j)
		}
		entries[i] = Entry{
			RelativePath: fmt.Sprintf("f_%04d.bin", i),
			Offset:       offset,
			Size:         uint32(entryPayloadSize),
		}
		payloads[i] = p
		offset += uint32(entryPayloadSize)
	}
	data := buildArcV2(entries, payloads)
	path := filepath.Join(tb.TempDir(), "big.arc")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		tb.Fatalf("WriteFile: %v", err)
	}
	return path
}

func BenchmarkReadArcArchiveInfo_16MB(b *testing.B) {
	arcPath := makeBenchArcFile(b, 256, 64*1024) // 16 MB
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		info, err := ReadArcArchiveInfo(arcPath)
		if err != nil {
			b.Fatal(err)
		}
		if len(info.Entries) != 256 {
			b.Fatal("unexpected entry count")
		}
	}
}
