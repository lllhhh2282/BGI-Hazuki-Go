package dsc

import (
	"bufio"
	"fmt"
	"image"
	"image/png"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/fastpng"
)

const (
	dscImageHeaderSize = 16
	maxImageDimension  = 8096
)

type dscPngBufferPool struct {
	ch chan *png.EncoderBuffer
}

func (p *dscPngBufferPool) Get() *png.EncoderBuffer {
	select {
	case b := <-p.ch:
		return b
	default:
		return nil
	}
}

func (p *dscPngBufferPool) Put(b *png.EncoderBuffer) {
	if b == nil {
		return
	}
	select {
	case p.ch <- b:
	default:
	}
}

var (
	sharedDscPngPool = &dscPngBufferPool{ch: make(chan *png.EncoderBuffer, max(4, runtime.NumCPU()))}
	sharedDscWriters = sync.Pool{
		New: func() any {
			return bufio.NewWriterSize(nil, 256*1024)
		},
	}
)

// IsDscImage reports whether data looks like a raw image stored inside a DSC
// container. The header is 16 bytes: width(2), height(2), bpp(1), then 11 zeros.
// Supported bpp values are 8, 24 and 32.
func IsDscImage(data []byte) bool {
	if len(data) < dscImageHeaderSize {
		return false
	}

	width := uint32(data[0]) | uint32(data[1])<<8
	height := uint32(data[2]) | uint32(data[3])<<8
	bpp := data[4]

	if width == 0 || width > maxImageDimension {
		return false
	}
	if height == 0 || height > maxImageDimension {
		return false
	}
	if bpp != 8 && bpp != 24 && bpp != 32 {
		return false
	}
	for i := 5; i < dscImageHeaderSize; i++ {
		if data[i] != 0 {
			return false
		}
	}

	expectedSize := int64(width) * int64(height) * int64(bpp) / 8
	return int64(len(data)-dscImageHeaderSize) >= expectedSize
}

// SaveDscImageAsPng decodes a DSC-embedded image and writes it to basePath.png
// using default PNG compression.
func SaveDscImageAsPng(data []byte, basePath string) error {
	return SaveDscImageAsPngWithCompression(data, basePath, png.DefaultCompression)
}

// SaveDscImageAsPngWithCompression decodes a DSC-embedded image and writes it
// to basePath.png with the requested PNG compression level.
func SaveDscImageAsPngWithCompression(data []byte, basePath string, level png.CompressionLevel) error {
	if !IsDscImage(data) {
		return fmt.Errorf("dsc: data is not a DSC image")
	}

	width := int(data[0]) | int(data[1])<<8
	height := int(data[2]) | int(data[3])<<8
	bpp := data[4]

	outputPath := basePath
	if !strings.HasSuffix(strings.ToLower(outputPath), ".png") {
		outputPath += ".png"
	}

	srcData := data[dscImageHeaderSize:]

	// Fast single-pass zero-copy PNG path for BestSpeed / NoCompression.
	if level == png.BestSpeed || level == png.NoCompression {
		switch bpp {
		case 8:
			return fastpng.EncodeFile(outputPath, srcData, width, height, fastpng.FormatGray8, false, level)
		case 24:
			return fastpng.EncodeFile(outputPath, srcData, width, height, fastpng.FormatBGR24, false, level)
		case 32:
			hasAlpha := false
			limit := width * height * 4
			for i := 3; i < limit; i += 4 {
				if srcData[i] != 0xFF {
					hasAlpha = true
					break
				}
			}
			return fastpng.EncodeFile(outputPath, srcData, width, height, fastpng.FormatBGRA32, hasAlpha, level)
		}
	}

	pixelCount := width * height
	pix := make([]uint8, pixelCount*4)

	switch bpp {
	case 8:
		_ = srcData[pixelCount-1]
		_ = pix[pixelCount*4-1]
		for i := 0; i < pixelCount; i++ {
			v := srcData[i]
			d := i * 4
			pix[d+0] = v
			pix[d+1] = v
			pix[d+2] = v
			pix[d+3] = 0xFF
		}
	case 24:
		_ = srcData[pixelCount*3-1]
		_ = pix[pixelCount*4-1]
		s := 0
		for d := 0; d < pixelCount*4; d += 4 {
			pix[d+0] = srcData[s+2]
			pix[d+1] = srcData[s+1]
			pix[d+2] = srcData[s+0]
			pix[d+3] = 0xFF
			s += 3
		}
	case 32:
		_ = srcData[pixelCount*4-1]
		_ = pix[pixelCount*4-1]
		for d := 0; d < pixelCount*4; d += 4 {
			pix[d+0] = srcData[d+2]
			pix[d+1] = srcData[d+1]
			pix[d+2] = srcData[d+0]
			pix[d+3] = srcData[d+3]
		}
	}

	out := &image.NRGBA{
		Pix:    pix,
		Stride: width * 4,
		Rect:   image.Rect(0, 0, width, height),
	}

	f, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("dsc: failed to create %s: %w", outputPath, err)
	}

	bw := sharedDscWriters.Get().(*bufio.Writer)
	bw.Reset(f)

	enc := png.Encoder{
		CompressionLevel: level,
		BufferPool:       sharedDscPngPool,
	}
	encodeErr := enc.Encode(bw, out)
	flushErr := bw.Flush()
	bw.Reset(nil)
	sharedDscWriters.Put(bw)
	closeErr := f.Close()

	if encodeErr != nil {
		return fmt.Errorf("dsc: failed to encode PNG %s: %w", outputPath, encodeErr)
	}
	if flushErr != nil {
		return fmt.Errorf("dsc: failed to flush PNG %s: %w", outputPath, flushErr)
	}
	if closeErr != nil {
		return fmt.Errorf("dsc: failed to close PNG %s: %w", outputPath, closeErr)
	}
	return nil
}
