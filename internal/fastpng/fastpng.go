// Package fastpng provides a high-throughput RFC 2083 PNG encoder specialized
// for BGI raster pixel formats (BGRA32, BGR24, Gray8). It fuses channel
// swizzling and PNG Sub filtering into a single pass, batches filtered
// scanlines into 64KB blocks for zlib, and reuses buffers via a bounded pool.
package fastpng

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image/png"
	"io"
	"os"
	"runtime"
)

// PixelFormat identifies the layout of raw input pixel bytes.
type PixelFormat int

const (
	// FormatGray8 is 1 byte per pixel grayscale.
	FormatGray8 PixelFormat = iota
	// FormatBGR24 is 3 bytes per pixel (B, G, R).
	FormatBGR24
	// FormatBGRA32 is 4 bytes per pixel (B, G, R, A).
	FormatBGRA32
)

const (
	ioBufSize       = 256 * 1024
	idatChunkSize   = 256 * 1024
	scanBatchTarget = 64 * 1024
)

type encoderState struct {
	bw      *bufio.Writer
	zwFast  *zlib.Writer
	zwNone  *zlib.Writer
	scanBuf []byte
	idatBuf []byte
}

var (
	statePool = make(chan *encoderState, max(4, runtime.NumCPU()))

	pngSignature  = [8]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	pngIENDChunk  = [12]byte{0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xAE, 0x42, 0x60, 0x82}
	idatTypeBytes = [4]byte{'I', 'D', 'A', 'T'}
	idatTypeCRC   = crc32.ChecksumIEEE(idatTypeBytes[:])
)

func getState() *encoderState {
	select {
	case st := <-statePool:
		return st
	default:
		return &encoderState{
			bw:      bufio.NewWriterSize(nil, ioBufSize),
			scanBuf: make([]byte, 0, scanBatchTarget+32*1024),
			idatBuf: make([]byte, 0, idatChunkSize),
		}
	}
}

func putState(st *encoderState) {
	st.bw.Reset(nil)
	if cap(st.scanBuf) > 256*1024 {
		st.scanBuf = make([]byte, 0, scanBatchTarget+32*1024)
	}
	select {
	case statePool <- st:
	default:
	}
}

type idatWriter struct {
	dst io.Writer
	buf []byte
	hdr [8]byte
	crc [4]byte
}

func (w *idatWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		space := cap(w.buf) - len(w.buf)
		if space == 0 {
			if err := w.flushChunk(); err != nil {
				return total - len(p), err
			}
			space = cap(w.buf)
		}
		n := len(p)
		if n > space {
			n = space
		}
		w.buf = append(w.buf, p[:n]...)
		p = p[n:]
	}
	return total, nil
}

func (w *idatWriter) flushChunk() error {
	if len(w.buf) == 0 {
		return nil
	}
	binary.BigEndian.PutUint32(w.hdr[0:4], uint32(len(w.buf)))
	copy(w.hdr[4:8], idatTypeBytes[:])
	if _, err := w.dst.Write(w.hdr[:]); err != nil {
		return err
	}
	if _, err := w.dst.Write(w.buf); err != nil {
		return err
	}
	sum := crc32.Update(idatTypeCRC, crc32.IEEETable, w.buf)
	binary.BigEndian.PutUint32(w.crc[:], sum)
	if _, err := w.dst.Write(w.crc[:]); err != nil {
		return err
	}
	w.buf = w.buf[:0]
	return nil
}

// EncodeFile encodes raw pixels directly to a PNG file at path using either
// png.BestSpeed (Sub filter + zlib.BestSpeed) or png.NoCompression (None filter
// + zlib.NoCompression).
//
// For FormatBGRA32, if hasAlpha is false the alpha channel is dropped and a
// smaller 24-bit RGB PNG (color type 2) is written.
func EncodeFile(path string, pixels []byte, width, height int, format PixelFormat, hasAlpha bool, level png.CompressionLevel) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("fastpng: invalid dimensions %dx%d", width, height)
	}

	var srcBpp, dstBpp int
	var colorType byte
	switch format {
	case FormatGray8:
		srcBpp = 1
		dstBpp = 1
		colorType = 0 // Grayscale
	case FormatBGR24:
		srcBpp = 3
		dstBpp = 3
		colorType = 2 // Truecolor RGB
	case FormatBGRA32:
		srcBpp = 4
		if hasAlpha {
			dstBpp = 4
			colorType = 6 // Truecolor RGBA
		} else {
			dstBpp = 3
			colorType = 2 // Truecolor RGB
		}
	default:
		return fmt.Errorf("fastpng: unsupported format %d", format)
	}

	expected := int64(width) * int64(height) * int64(srcBpp)
	if int64(len(pixels)) < expected {
		return fmt.Errorf("fastpng: pixel buffer too small (%d < %d)", len(pixels), expected)
	}

	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("fastpng: failed to create %s: %w", path, err)
	}

	st := getState()
	defer putState(st)
	st.bw.Reset(f)

	// Write PNG signature + IHDR chunk (33 bytes).
	var head [33]byte
	copy(head[0:8], pngSignature[:])
	binary.BigEndian.PutUint32(head[8:12], 13)
	copy(head[12:16], "IHDR")
	binary.BigEndian.PutUint32(head[16:20], uint32(width))
	binary.BigEndian.PutUint32(head[20:24], uint32(height))
	head[24] = 8 // bit depth
	head[25] = colorType
	head[26] = 0 // deflate
	head[27] = 0 // adaptive filtering
	head[28] = 0 // non-interlaced
	binary.BigEndian.PutUint32(head[29:33], crc32.ChecksumIEEE(head[12:29]))

	if _, err := st.bw.Write(head[:]); err != nil {
		_ = f.Close()
		return fmt.Errorf("fastpng: write header %s: %w", path, err)
	}

	iw := idatWriter{
		dst: st.bw,
		buf: st.idatBuf[:0],
	}

	var zw *zlib.Writer
	if level == png.NoCompression {
		if st.zwNone == nil {
			st.zwNone, err = zlib.NewWriterLevel(&iw, zlib.NoCompression)
			if err != nil {
				_ = f.Close()
				return fmt.Errorf("fastpng: init zlib: %w", err)
			}
		} else {
			st.zwNone.Reset(&iw)
		}
		zw = st.zwNone
	} else {
		if st.zwFast == nil {
			st.zwFast, err = zlib.NewWriterLevel(&iw, zlib.BestSpeed)
			if err != nil {
				_ = f.Close()
				return fmt.Errorf("fastpng: init zlib: %w", err)
			}
		} else {
			st.zwFast.Reset(&iw)
		}
		zw = st.zwFast
	}

	rowLen := 1 + width*dstBpp
	batchCap := scanBatchTarget
	if batchCap < rowLen {
		batchCap = rowLen
	}
	// Round batchCap up to hold at least a whole number of rows comfortably.
	rowsPerBatch := batchCap / rowLen
	if rowsPerBatch < 1 {
		rowsPerBatch = 1
	}
	bufNeeded := rowsPerBatch * rowLen
	if cap(st.scanBuf) < bufNeeded {
		st.scanBuf = make([]byte, bufNeeded)
	}
	scanBuf := st.scanBuf[:bufNeeded]

	srcStride := width * srcBpp
	useSub := level != png.NoCompression
	var writeErr error

	for y := 0; y < height; {
		rows := height - y
		if rows > rowsPerBatch {
			rows = rowsPerBatch
		}
		batchBytes := rows * rowLen
		outPos := 0

		for r := 0; r < rows; r++ {
			srcOff := (y + r) * srcStride
			src := pixels[srcOff : srcOff+srcStride]
			dst := scanBuf[outPos : outPos+rowLen]
			filterScanline(dst, src, width, format, colorType, useSub)
			outPos += rowLen
		}

		if _, writeErr = zw.Write(scanBuf[:batchBytes]); writeErr != nil {
			break
		}
		y += rows
	}

	zCloseErr := zw.Close()
	idatErr := iw.flushChunk()
	st.idatBuf = iw.buf[:0]
	var iendErr error
	if writeErr == nil && zCloseErr == nil && idatErr == nil {
		_, iendErr = st.bw.Write(pngIENDChunk[:])
	}
	flushErr := st.bw.Flush()
	closeErr := f.Close()

	if writeErr != nil {
		return fmt.Errorf("fastpng: encode %s: %w", path, writeErr)
	}
	if zCloseErr != nil {
		return fmt.Errorf("fastpng: finalize %s: %w", path, zCloseErr)
	}
	if idatErr != nil {
		return fmt.Errorf("fastpng: write IDAT %s: %w", path, idatErr)
	}
	if iendErr != nil {
		return fmt.Errorf("fastpng: write IEND %s: %w", path, iendErr)
	}
	if flushErr != nil {
		return fmt.Errorf("fastpng: flush %s: %w", path, flushErr)
	}
	if closeErr != nil {
		return fmt.Errorf("fastpng: close %s: %w", path, closeErr)
	}
	return nil
}

func filterScanline(dst, src []byte, width int, format PixelFormat, colorType byte, useSub bool) {
	if width == 0 {
		dst[0] = 0
		return
	}
	_ = src[len(src)-1]
	_ = dst[len(dst)-1]

	switch format {
	case FormatBGRA32:
		if colorType == 6 { // RGBA
			if useSub {
				dst[0] = 1
				var pR, pG, pB, pA uint8
				s, d := 0, 1
				for i := 0; i < width; i++ {
					b := src[s+0]
					g := src[s+1]
					r := src[s+2]
					a := src[s+3]
					dst[d+0] = r - pR
					dst[d+1] = g - pG
					dst[d+2] = b - pB
					dst[d+3] = a - pA
					pR, pG, pB, pA = r, g, b, a
					s += 4
					d += 4
				}
			} else {
				dst[0] = 0
				s, d := 0, 1
				for i := 0; i < width; i++ {
					dst[d+0] = src[s+2]
					dst[d+1] = src[s+1]
					dst[d+2] = src[s+0]
					dst[d+3] = src[s+3]
					s += 4
					d += 4
				}
			}
		} else { // RGB from BGRA32
			if useSub {
				dst[0] = 1
				var pR, pG, pB uint8
				s, d := 0, 1
				for i := 0; i < width; i++ {
					b := src[s+0]
					g := src[s+1]
					r := src[s+2]
					dst[d+0] = r - pR
					dst[d+1] = g - pG
					dst[d+2] = b - pB
					pR, pG, pB = r, g, b
					s += 4
					d += 3
				}
			} else {
				dst[0] = 0
				s, d := 0, 1
				for i := 0; i < width; i++ {
					dst[d+0] = src[s+2]
					dst[d+1] = src[s+1]
					dst[d+2] = src[s+0]
					s += 4
					d += 3
				}
			}
		}

	case FormatBGR24:
		if useSub {
			dst[0] = 1
			var pR, pG, pB uint8
			s, d := 0, 1
			for i := 0; i < width; i++ {
				b := src[s+0]
				g := src[s+1]
				r := src[s+2]
				dst[d+0] = r - pR
				dst[d+1] = g - pG
				dst[d+2] = b - pB
				pR, pG, pB = r, g, b
				s += 3
				d += 3
			}
		} else {
			dst[0] = 0
			s, d := 0, 1
			for i := 0; i < width; i++ {
				dst[d+0] = src[s+2]
				dst[d+1] = src[s+1]
				dst[d+2] = src[s+0]
				s += 3
				d += 3
			}
		}

	case FormatGray8:
		if useSub {
			dst[0] = 1
			var prev uint8
			for i := 0; i < width; i++ {
				v := src[i]
				dst[1+i] = v - prev
				prev = v
			}
		} else {
			dst[0] = 0
			copy(dst[1:], src[:width])
		}
	}
}
