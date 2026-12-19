package cbg

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/binutil"
)

func makeSyntheticRaster(width, height uint32, withAlpha bool) *RasterImage {
	img := &RasterImage{
		Width:    width,
		Height:   height,
		HasAlpha: withAlpha,
		Pixels:   make([]uint8, width*height*4),
	}
	for y := uint32(0); y < height; y++ {
		for x := uint32(0); x < width; x++ {
			off := (y*width + x) * 4
			// Smooth gradients + fine blocks to exercise both RLE/Huffman and PNG filters.
			r := uint8((x*255)/width + (y&7)*3)
			g := uint8((y*255)/height + (x&7)*2)
			b := uint8(((x + y) * 127) / (width + height))
			a := uint8(0xFF)
			if withAlpha {
				if (x/16+y/16)%4 == 0 {
					a = 0x80
				} else if x < 16 {
					a = 0x00
				}
			}
			img.Pixels[off+0] = b
			img.Pixels[off+1] = g
			img.Pixels[off+2] = r
			img.Pixels[off+3] = a
		}
	}
	return img
}

func makeSyntheticCbgV1Bytes(tb testing.TB, width, height uint32, withAlpha bool) []byte {
	tb.Helper()
	dir := tb.TempDir()
	path := filepath.Join(dir, "synth.cbg")
	if err := EncodeCbg(makeSyntheticRaster(width, height, withAlpha), path); err != nil {
		tb.Fatalf("EncodeCbg: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		tb.Fatalf("ReadFile: %v", err)
	}
	return data
}

func buildV2CodeTable(tree *huffmanTreeV2) map[int]huffmanCode {
	codes := make(map[int]huffmanCode)
	var walk func(idx int, bits uint32, depth int)
	walk = func(idx int, bits uint32, depth int) {
		n := tree.nodes[idx]
		if !n.isParent {
			codes[idx] = huffmanCode{bits: bits, bitCount: depth}
			return
		}
		walk(n.left, bits<<1, depth+1)
		walk(n.right, (bits<<1)|1, depth+1)
	}
	walk(len(tree.nodes)-1, 0, 0)
	return codes
}

func makeSyntheticCbgV2Bytes(width, height int, withAlpha bool) []byte {
	paddedW := (width + 7) & ^7
	paddedH := (height + 7) & ^7
	yBlocks := paddedH / 8
	bpp := uint32(24)
	if withAlpha {
		bpp = 32
	}

	dctPlain := make([]byte, 0x80)
	for i := range dctPlain {
		dctPlain[i] = byte(2 + (i & 7))
	}
	dctEnc := append([]byte(nil), dctPlain...)
	const key uint32 = 0x13572468
	sum, xor := encrypt(dctEnc, key)

	weights1 := make([]uint32, 0x10)
	weights1[0] = 50
	weights1[1] = 20
	weights1[2] = 15
	weights1[3] = 10
	weights1[4] = 5

	weights2 := make([]uint32, 0xB0)
	weights2[0x00] = 100 // EOB
	weights2[0x0F] = 10  // skip 16
	weights2[0x10] = 40  // 1 bit, 0 zero run
	weights2[0x21] = 25  // 2 bits, 1 zero run
	weights2[0x32] = 15  // 3 bits, 2 zero run

	tree1 := newHuffmanTreeV2(weights1)
	tree2 := newHuffmanTreeV2(weights2)
	codes1 := buildV2CodeTable(tree1)
	codes2 := buildV2CodeTable(tree2)

	var stream bytes.Buffer
	for _, w := range weights1 {
		binutil.WriteVarInt(&stream, w)
	}
	for _, w := range weights2 {
		binutil.WriteVarInt(&stream, w)
	}

	padSkip := ((paddedW >> 3) + 7) >> 3
	blockCountVal := uint32(paddedW * 8 * 3)
	numBlocks := int(blockCountVal / 64)

	strips := make([][]byte, yBlocks)
	for sy := 0; sy < yBlocks; sy++ {
		var sb bytes.Buffer
		sb.Write(make([]byte, padSkip))
		binutil.WriteVarInt(&sb, blockCountVal)

		var bitBuf bytes.Buffer
		bw := newMsbBitWriter(&bitBuf)
		// DC tokens
		for b := 0; b < numBlocks; b++ {
			tok := (sy + b) % 5
			c := codes1[tok]
			bw.write(c.bits, c.bitCount)
			if tok > 0 {
				val := uint32((b + sy) & ((1 << tok) - 1))
				bw.write(val, tok)
			}
		}
		// Byte-align between DC and AC
		bw.finish()

		// AC tokens
		for b := 0; b < numBlocks; b++ {
			for k := 0; k < 4; k++ {
				var tok int
				switch (b + sy + k) % 4 {
				case 0:
					tok = 0x10
				case 1:
					tok = 0x21
				case 2:
					tok = 0x32
				default:
					tok = 0x0F
				}
				c := codes2[tok]
				bw.write(c.bits, c.bitCount)
				if tok != 0x0F {
					nbits := tok >> 4
					bw.write(uint32((b+k)&((1<<nbits)-1)), nbits)
				}
			}
			eob := codes2[0]
			bw.write(eob.bits, eob.bitCount)
		}
		sb.Write(bw.finish())
		strips[sy] = sb.Bytes()
	}

	// Build alpha section (marker=1 + literal & LZ copy commands).
	var alphaBuf bytes.Buffer
	if withAlpha {
		_ = binary.Write(&alphaBuf, binary.LittleEndian, uint32(1))
		totalPixels := paddedW * paddedH
		written := 0
		for written < totalPixels {
			// 8 literal bytes per control byte (ctl = 0x00)
			if written >= 8 && totalPixels-written >= 16 {
				// Use 1 LZ back-ref (xoff=-4 -> 0x3C, yoff=0, count=16-3=13) + 7 literals
				alphaBuf.WriteByte(0x01)
				cmd := uint16(0x3C) | (uint16(13) << 9)
				alphaBuf.WriteByte(byte(cmd))
				alphaBuf.WriteByte(byte(cmd >> 8))
				written += 16
				for i := 0; i < 7 && written < totalPixels; i++ {
					alphaBuf.WriteByte(byte((written * 13) & 0xFF))
					written++
				}
			} else {
				alphaBuf.WriteByte(0x00)
				for i := 0; i < 8 && written < totalPixels; i++ {
					alphaBuf.WriteByte(byte(0x80 + (written & 0x7F)))
					written++
				}
			}
		}
	}

	inputBase := stream.Len() + (yBlocks+1)*4
	curRel := 0
	for sy := 0; sy < yBlocks; sy++ {
		_ = binary.Write(&stream, binary.LittleEndian, int32(inputBase+curRel))
		curRel += len(strips[sy])
	}
	_ = binary.Write(&stream, binary.LittleEndian, int32(inputBase+curRel)) // alpha offset

	for _, s := range strips {
		stream.Write(s)
	}
	stream.Write(alphaBuf.Bytes())

	hdr := &cbgHeader{
		Width:        uint16(width),
		Height:       uint16(height),
		BitsPerPixel: bpp,
		Key:          key,
		EncLength:    uint32(len(dctEnc)),
		ChecksumSum:  sum,
		ChecksumXor:  xor,
		Version:      2,
	}

	var out bytes.Buffer
	writeHeader(&out, hdr)
	out.Write(dctEnc)
	out.Write(stream.Bytes())
	return out.Bytes()
}

func TestV2DecodeSynthetic(t *testing.T) {
	data := makeSyntheticCbgV2Bytes(64, 48, true)
	img, err := DecodeCbgBytes(data)
	if err != nil {
		t.Fatalf("DecodeCbgBytes v2 failed: %v", err)
	}
	if img.Width != 64 || img.Height != 48 {
		t.Fatalf("unexpected dimensions: %dx%d", img.Width, img.Height)
	}
	if len(img.Pixels) != 64*48*4 {
		t.Fatalf("unexpected pixel buffer len: %d", len(img.Pixels))
	}
	if !img.HasAlpha {
		t.Fatalf("expected HasAlpha=true")
	}
	sum := sha256.Sum256(img.Pixels)
	const want64 = "d054b5e605e55df1c7c2f5ae443248a00c4690d860f7d951a5877ea29b65f667"
	if got := hex.EncodeToString(sum[:]); got != want64 {
		t.Fatalf("V2 64x48 pixel hash mismatch: got %s, want %s", got, want64)
	}

	data2 := makeSyntheticCbgV2Bytes(53, 37, true) // non-multiple of 8 dimensions
	img2, err := DecodeCbgBytes(data2)
	if err != nil {
		t.Fatalf("DecodeCbgBytes v2 (53x37) failed: %v", err)
	}
	sum2 := sha256.Sum256(img2.Pixels)
	const want53 = "e9d025b5f5934999901fdb53cf18fb93e6a3f6cb4c6f42be3df1ab657ea0d315"
	if got := hex.EncodeToString(sum2[:]); got != want53 {
		t.Fatalf("V2 53x37 pixel hash mismatch: got %s, want %s", got, want53)
	}
}

func BenchmarkDecodeCbgV1_512x512_RGBA(b *testing.B) {
	data := makeSyntheticCbgV1Bytes(b, 512, 512, true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		img, err := DecodeCbgBytes(data)
		if err != nil {
			b.Fatal(err)
		}
		if img.Width != 512 {
			b.Fatal("bad width")
		}
	}
}

func BenchmarkDecodeCbgV2_512x512_RGBA(b *testing.B) {
	data := makeSyntheticCbgV2Bytes(512, 512, true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		img, err := DecodeCbgBytes(data)
		if err != nil {
			b.Fatal(err)
		}
		if img.Width != 512 {
			b.Fatal("bad width")
		}
	}
}

func BenchmarkSavePng_512x512_RGBA(b *testing.B) {
	img := makeSyntheticRaster(512, 512, true)
	outPath := filepath.Join(b.TempDir(), "out.png")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := SavePng(img, outPath); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSavePng_512x512_RGB(b *testing.B) {
	img := makeSyntheticRaster(512, 512, false)
	outPath := filepath.Join(b.TempDir(), "out.png")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := SavePng(img, outPath); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSavePng_512x512_RGBA_BestSpeed_InPlace(b *testing.B) {
	base := makeSyntheticRaster(512, 512, true)
	outPath := filepath.Join(b.TempDir(), "out.png")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := SavePngInPlaceWithCompression(base, outPath, png.BestSpeed); err != nil {
			b.Fatal(err)
		}
	}
}
