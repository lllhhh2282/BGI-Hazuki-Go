package fastpng

import (
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestEncodeFilePixelExact(t *testing.T) {
	dir := t.TempDir()
	dims := [][2]int{{1, 1}, {17, 13}, {128, 96}}
	levels := []png.CompressionLevel{png.BestSpeed, png.NoCompression}

	for _, d := range dims {
		w, h := d[0], d[1]
		for _, lv := range levels {
			// 1. Gray8
			gray := make([]byte, w*h)
			for i := range gray {
				gray[i] = byte((i * 37) & 0xFF)
			}
			pGray := filepath.Join(dir, "gray.png")
			if err := EncodeFile(pGray, gray, w, h, FormatGray8, false, lv); err != nil {
				t.Fatalf("Gray8 %dx%d: %v", w, h, err)
			}
			f, err := os.Open(pGray)
			if err != nil {
				t.Fatal(err)
			}
			img, err := png.Decode(f)
			f.Close()
			if err != nil {
				t.Fatalf("decode Gray8: %v", err)
			}
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
					want := gray[y*w+x]
					if got.R != want || got.G != want || got.B != want || got.A != 0xFF {
						t.Fatalf("Gray8 pixel (%d,%d) mismatch: got %+v want %d", x, y, got, want)
					}
				}
			}

			// 2. BGR24
			bgr := make([]byte, w*h*3)
			for i := 0; i < w*h; i++ {
				bgr[i*3+0] = byte((i * 11) & 0xFF)
				bgr[i*3+1] = byte((i * 23) & 0xFF)
				bgr[i*3+2] = byte((i * 41) & 0xFF)
			}
			pBGR := filepath.Join(dir, "bgr24.png")
			if err := EncodeFile(pBGR, bgr, w, h, FormatBGR24, false, lv); err != nil {
				t.Fatalf("BGR24 %dx%d: %v", w, h, err)
			}
			f, err = os.Open(pBGR)
			if err != nil {
				t.Fatal(err)
			}
			img, err = png.Decode(f)
			f.Close()
			if err != nil {
				t.Fatalf("decode BGR24: %v", err)
			}
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
					off := (y*w + x) * 3
					if got.B != bgr[off] || got.G != bgr[off+1] || got.R != bgr[off+2] || got.A != 0xFF {
						t.Fatalf("BGR24 pixel (%d,%d) mismatch", x, y)
					}
				}
			}

			// 3. BGRA32 (with alpha)
			bgra := make([]byte, w*h*4)
			for i := 0; i < w*h; i++ {
				bgra[i*4+0] = byte((i * 13) & 0xFF)
				bgra[i*4+1] = byte((i * 29) & 0xFF)
				bgra[i*4+2] = byte((i * 47) & 0xFF)
				bgra[i*4+3] = byte((i * 53) & 0xFF)
			}
			pBGRA := filepath.Join(dir, "bgra32.png")
			if err := EncodeFile(pBGRA, bgra, w, h, FormatBGRA32, true, lv); err != nil {
				t.Fatalf("BGRA32 %dx%d: %v", w, h, err)
			}
			f, err = os.Open(pBGRA)
			if err != nil {
				t.Fatal(err)
			}
			img, err = png.Decode(f)
			f.Close()
			if err != nil {
				t.Fatalf("decode BGRA32: %v", err)
			}
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
					off := (y*w + x) * 4
					if got.B != bgra[off] || got.G != bgra[off+1] || got.R != bgra[off+2] || got.A != bgra[off+3] {
						t.Fatalf("BGRA32 pixel (%d,%d) mismatch: got %+v want BGRA(%d,%d,%d,%d)",
							x, y, got, bgra[off], bgra[off+1], bgra[off+2], bgra[off+3])
					}
				}
			}
		}
	}
}
