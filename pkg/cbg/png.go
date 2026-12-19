package cbg

import (
	"bufio"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"runtime"
	"sync"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/fastpng"
)

type pngBufferPool struct {
	ch chan *png.EncoderBuffer
}

func newPngBufferPool(capacity int) *pngBufferPool {
	if capacity < 4 {
		capacity = 4
	}
	return &pngBufferPool{ch: make(chan *png.EncoderBuffer, capacity)}
}

func (p *pngBufferPool) Get() *png.EncoderBuffer {
	select {
	case b := <-p.ch:
		return b
	default:
		return nil
	}
}

func (p *pngBufferPool) Put(b *png.EncoderBuffer) {
	if b == nil {
		return
	}
	select {
	case p.ch <- b:
	default:
	}
}

var (
	sharedPngBufferPool = newPngBufferPool(max(4, runtime.NumCPU()))
	sharedBufioWriters  = sync.Pool{
		New: func() any {
			return bufio.NewWriterSize(nil, 256*1024)
		},
	}
)

// LoadPng reads a PNG file and converts it to a BGRA32 RasterImage.
func LoadPng(path string) (*RasterImage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cbg: failed to open %s: %w", path, err)
	}
	defer f.Close()

	img, err := png.Decode(bufio.NewReaderSize(f, 64*1024))
	if err != nil {
		return nil, fmt.Errorf("cbg: failed to decode PNG %s: %w", path, err)
	}

	bounds := img.Bounds()
	width := uint32(bounds.Dx())
	height := uint32(bounds.Dy())
	out := &RasterImage{
		Width:  width,
		Height: height,
		Pixels: make([]uint8, width*height*4),
	}

	switch src := img.(type) {
	case *image.NRGBA:
		hasAlpha := false
		w := int(width)
		h := int(height)
		rowBytes := w * 4
		for y := 0; y < h; y++ {
			sRow := src.Pix[y*src.Stride : y*src.Stride+rowBytes]
			dRow := out.Pixels[y*rowBytes : (y+1)*rowBytes]
			for x := 0; x < rowBytes; x += 4 {
				dRow[x+0] = sRow[x+2]
				dRow[x+1] = sRow[x+1]
				dRow[x+2] = sRow[x+0]
				a := sRow[x+3]
				dRow[x+3] = a
				if a != 0xFF {
					hasAlpha = true
				}
			}
		}
		out.HasAlpha = hasAlpha
		return out, nil

	case *image.Gray:
		w := int(width)
		h := int(height)
		for y := 0; y < h; y++ {
			sRow := src.Pix[y*src.Stride : y*src.Stride+w]
			dRow := out.Pixels[y*w*4 : (y+1)*w*4]
			for x := 0; x < w; x++ {
				v := sRow[x]
				d := x * 4
				dRow[d+0] = v
				dRow[d+1] = v
				dRow[d+2] = v
				dRow[d+3] = 0xFF
			}
		}
		return out, nil

	default:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				nrgba := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				dst := uint32(y-bounds.Min.Y)*width*4 + uint32(x-bounds.Min.X)*4
				out.Pixels[dst+0] = nrgba.B
				out.Pixels[dst+1] = nrgba.G
				out.Pixels[dst+2] = nrgba.R
				out.Pixels[dst+3] = nrgba.A
				if nrgba.A != 0xFF {
					out.HasAlpha = true
				}
			}
		}
		return out, nil
	}
}

// SavePng saves a BGRA32 RasterImage as a PNG file using default compression
// without mutating img.Pixels.
func SavePng(img *RasterImage, path string) error {
	return SavePngWithCompression(img, path, png.DefaultCompression)
}

// SavePngWithCompression saves a BGRA32 RasterImage as a PNG file with the
// specified PNG compression level without mutating img.Pixels.
func SavePngWithCompression(img *RasterImage, path string, level png.CompressionLevel) error {
	if err := validateRasterImage(img); err != nil {
		return err
	}
	if level == png.BestSpeed || level == png.NoCompression {
		hasAlpha := img.HasAlpha
		if !hasAlpha {
			hasAlpha = pixelsHaveAlpha(img.Pixels)
		}
		return fastpng.EncodeFile(path, img.Pixels, int(img.Width), int(img.Height), fastpng.FormatBGRA32, hasAlpha, level)
	}

	pix := make([]uint8, len(img.Pixels))
	swapBGRAtoRGBA(pix, img.Pixels)
	return encodeNRGBAToPng(pix, int(img.Width), int(img.Height), path, level)
}

// SavePngInPlaceWithCompression saves a BGRA32 RasterImage as a PNG file,
// avoiding full-image copies when possible. For DefaultCompression/BestCompression,
// img.Pixels may be converted from BGRA to RGBA in place; callers must not
// rely on img.Pixels remaining BGRA afterwards.
func SavePngInPlaceWithCompression(img *RasterImage, path string, level png.CompressionLevel) error {
	if err := validateRasterImage(img); err != nil {
		return err
	}
	if level == png.BestSpeed || level == png.NoCompression {
		return fastpng.EncodeFile(path, img.Pixels, int(img.Width), int(img.Height), fastpng.FormatBGRA32, img.HasAlpha, level)
	}

	swapBGRAtoRGBAInPlace(img.Pixels)
	return encodeNRGBAToPng(img.Pixels, int(img.Width), int(img.Height), path, level)
}

func pixelsHaveAlpha(pixels []uint8) bool {
	for i := 3; i < len(pixels); i += 4 {
		if pixels[i] != 0xFF {
			return true
		}
	}
	return false
}

func validateRasterImage(img *RasterImage) error {
	if img == nil {
		return fmt.Errorf("cbg: nil image")
	}
	expected := int64(img.Width) * int64(img.Height) * 4
	if int64(len(img.Pixels)) != expected {
		return fmt.Errorf("cbg: pixel buffer size %d does not match %dx%dx4", len(img.Pixels), img.Width, img.Height)
	}
	return nil
}

func swapBGRAtoRGBA(dst, src []uint8) {
	n := len(src)
	if n == 0 {
		return
	}
	_ = dst[n-1]
	_ = src[n-1]
	for i := 0; i < n; i += 4 {
		dst[i+0] = src[i+2]
		dst[i+1] = src[i+1]
		dst[i+2] = src[i+0]
		dst[i+3] = src[i+3]
	}
}

func swapBGRAtoRGBAInPlace(pix []uint8) {
	n := len(pix)
	if n == 0 {
		return
	}
	_ = pix[n-1]
	for i := 0; i < n; i += 4 {
		pix[i+0], pix[i+2] = pix[i+2], pix[i+0]
	}
}

func encodeNRGBAToPng(rgbaPix []uint8, width, height int, path string, level png.CompressionLevel) error {
	out := &image.NRGBA{
		Pix:    rgbaPix,
		Stride: width * 4,
		Rect:   image.Rect(0, 0, width, height),
	}

	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("cbg: failed to create %s: %w", path, err)
	}

	bw := sharedBufioWriters.Get().(*bufio.Writer)
	bw.Reset(f)

	enc := png.Encoder{
		CompressionLevel: level,
		BufferPool:       sharedPngBufferPool,
	}
	encodeErr := enc.Encode(bw, out)
	flushErr := bw.Flush()
	bw.Reset(nil)
	sharedBufioWriters.Put(bw)
	closeErr := f.Close()

	if encodeErr != nil {
		return fmt.Errorf("cbg: failed to encode PNG %s: %w", path, encodeErr)
	}
	if flushErr != nil {
		return fmt.Errorf("cbg: failed to flush PNG %s: %w", path, flushErr)
	}
	if closeErr != nil {
		return fmt.Errorf("cbg: failed to close PNG %s: %w", path, closeErr)
	}
	return nil
}
