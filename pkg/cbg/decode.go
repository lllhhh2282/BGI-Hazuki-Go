package cbg

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image/png"
	"math/bits"
	"os"
	"runtime"
	"sort"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/binutil"
	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/codec"
	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/fastpng"
)

var (
	rleScratchPool    = make(chan []byte, max(4, runtime.NumCPU()))
	packedScratchPool = make(chan []byte, max(4, runtime.NumCPU()))
)

func getRleScratch(size int) []byte {
	select {
	case b := <-rleScratchPool:
		if cap(b) >= size {
			return b[:size]
		}
	default:
	}
	return make([]byte, size)
}

func putRleScratch(b []byte) {
	const maxRetain = 8 * 1024 * 1024
	if b == nil || cap(b) > maxRetain {
		return
	}
	select {
	case rleScratchPool <- b[:0]:
	default:
	}
}

func getPackedScratch(size int) []byte {
	select {
	case b := <-packedScratchPool:
		if cap(b) >= size {
			return b[:size]
		}
	default:
	}
	return nil
}

func putPackedScratch(b []byte) {
	const maxRetain = 16 * 1024 * 1024
	if b == nil || cap(b) > maxRetain {
		return
	}
	select {
	case packedScratchPool <- b[:0]:
	default:
	}
}

// DecodeCbg decodes a CBG image file into a RasterImage.
func DecodeCbg(path string) (*RasterImage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cbg: failed to read %s: %w", path, err)
	}
	img, err := DecodeCbgBytes(data)
	if err != nil {
		return nil, fmt.Errorf("cbg: %s: %w", path, err)
	}
	return img, nil
}

// DecodeCbgBytes decodes CBG image bytes into a RasterImage.
func DecodeCbgBytes(data []byte) (*RasterImage, error) {
	if len(data) < headerSize {
		return nil, fmt.Errorf("cbg: file too small (%d bytes)", len(data))
	}
	if !bytes.Equal(data[:magicSize], magic) {
		return nil, ErrNotCbg
	}

	hdr, err := readHeader(data)
	if err != nil {
		return nil, err
	}
	if int(hdr.EncLength) > len(data)-headerSize {
		return nil, fmt.Errorf("cbg: encrypted length %d exceeds file size", hdr.EncLength)
	}

	var encryptedStack [512]byte
	var encrypted []byte
	if int(hdr.EncLength) <= len(encryptedStack) {
		encrypted = encryptedStack[:hdr.EncLength]
	} else {
		encrypted = make([]byte, hdr.EncLength)
	}
	copy(encrypted, data[headerSize:headerSize+int(hdr.EncLength)])
	actualSum, actualXor, err := decrypt(encrypted, hdr.Key)
	if err != nil {
		return nil, fmt.Errorf("cbg: decrypt failed: %w", err)
	}
	if actualSum != hdr.ChecksumSum || actualXor != hdr.ChecksumXor {
		return nil, fmt.Errorf("cbg: checksum mismatch")
	}

	compressed := data[headerSize+int(hdr.EncLength):]

	switch hdr.Version {
	case 1:
		return decodeV1(hdr, encrypted, compressed)
	case 2:
		return decodeV2(hdr, encrypted, compressed)
	default:
		return nil, fmt.Errorf("cbg: unsupported version %d", hdr.Version)
	}
}

// DecodeCbgBytesToPng decodes CBG image bytes and writes them directly to a
// PNG file at outputPath. For CBG v1 with BestSpeed/NoCompression, this fuses
// decoding and PNG encoding using pooled pixel buffers, completely skipping
// intermediate BGRA32 expansion for 24-bit BGR and 8-bit grayscale images.
func DecodeCbgBytesToPng(data []byte, outputPath string, level png.CompressionLevel) error {
	if len(data) < headerSize {
		return fmt.Errorf("cbg: file too small (%d bytes)", len(data))
	}
	if !bytes.Equal(data[:magicSize], magic) {
		return ErrNotCbg
	}

	hdr, err := readHeader(data)
	if err != nil {
		return err
	}
	if int(hdr.EncLength) > len(data)-headerSize {
		return fmt.Errorf("cbg: encrypted length %d exceeds file size", hdr.EncLength)
	}

	var encryptedStack [512]byte
	var encrypted []byte
	if int(hdr.EncLength) <= len(encryptedStack) {
		encrypted = encryptedStack[:hdr.EncLength]
	} else {
		encrypted = make([]byte, hdr.EncLength)
	}
	copy(encrypted, data[headerSize:headerSize+int(hdr.EncLength)])
	actualSum, actualXor, err := decrypt(encrypted, hdr.Key)
	if err != nil {
		return fmt.Errorf("cbg: decrypt failed: %w", err)
	}
	if actualSum != hdr.ChecksumSum || actualXor != hdr.ChecksumXor {
		return fmt.Errorf("cbg: checksum mismatch")
	}

	compressed := data[headerSize+int(hdr.EncLength):]

	if hdr.Version == 1 && (level == png.BestSpeed || level == png.NoCompression) {
		return decodeV1DirectToPng(hdr, encrypted, compressed, outputPath, level)
	}

	var img *RasterImage
	switch hdr.Version {
	case 1:
		img, err = decodeV1(hdr, encrypted, compressed)
	case 2:
		img, err = decodeV2(hdr, encrypted, compressed)
	default:
		return fmt.Errorf("cbg: unsupported version %d", hdr.Version)
	}
	if err != nil {
		return err
	}
	return SavePngInPlaceWithCompression(img, outputPath, level)
}

func decodeV1DirectToPng(hdr *cbgHeader, decrypted, compressed []byte, outputPath string, level png.CompressionLevel) error {
	if hdr.BitsPerPixel != 8 && hdr.BitsPerPixel != 16 && hdr.BitsPerPixel != 24 && hdr.BitsPerPixel != 32 {
		return fmt.Errorf("cbg v1: unsupported bits per pixel %d", hdr.BitsPerPixel)
	}
	channels := hdr.BitsPerPixel / 8

	freqs, err := readFrequencies(decrypted)
	if err != nil {
		return fmt.Errorf("cbg v1: %w", err)
	}
	tree := buildHuffmanTree(freqs)
	if tree == nil {
		return fmt.Errorf("cbg v1: failed to build huffman tree")
	}

	rleSize := int(hdr.IntermediateLength)
	rleBuf := getRleScratch(rleSize)
	defer putRleScratch(rleBuf)

	rleData, err := huffmanDecodeInto(compressed, rleSize, tree, rleBuf)
	if err != nil {
		return fmt.Errorf("cbg v1: huffman decode failed: %w", err)
	}

	w := int(hdr.Width)
	h := int(hdr.Height)
	expectedPacked := w * h * int(channels)
	packedBuf := getPackedScratch(expectedPacked)
	packed, err := codec.DecodeRLEInto(rleData, expectedPacked, packedBuf)
	if err != nil {
		if packedBuf != nil {
			putPackedScratch(packedBuf)
		}
		return fmt.Errorf("cbg v1: RLE decode failed: %w", err)
	}
	defer putPackedScratch(packed)

	reverseAverageSampling(packed, uint32(w), uint32(h), channels)

	switch channels {
	case 1:
		return fastpng.EncodeFile(outputPath, packed, w, h, fastpng.FormatGray8, false, level)
	case 3:
		return fastpng.EncodeFile(outputPath, packed, w, h, fastpng.FormatBGR24, false, level)
	case 4:
		hasAlpha := pixelsHaveAlpha(packed)
		return fastpng.EncodeFile(outputPath, packed, w, h, fastpng.FormatBGRA32, hasAlpha, level)
	default:
		img := unpackPixels(packed, uint32(w), uint32(h), channels)
		return SavePngInPlaceWithCompression(img, outputPath, level)
	}
}

// ===================== Fast MSB Bit Reader & Lookup Table =====================

const (
	wordBits        = bits.UintSize // 32 on 32-bit arch, 64 on 64-bit arch
	huffLutBits     = 11
	huffLutSize     = 1 << huffLutBits
	huffLutContinue = uint32(0x80000000)
	huffLutInvalid  = uint32(0xFFFFFFFF)
)

// msbBitReader reads bits from a byte slice in big-endian bit order using a
// native-word left-aligned bit buffer (32-bit on 32-bit arches, 64-bit on 64-bit).
type msbBitReader struct {
	data []byte
	pos  int
	buf  uint
	bits int
}

func newMsbBitReader(data []byte) msbBitReader {
	r := msbBitReader{data: data}
	r.refill()
	return r
}

func (r *msbBitReader) refill() {
	if wordBits == 64 {
		for r.bits <= 32 && r.pos+4 <= len(r.data) {
			v := uint(binary.BigEndian.Uint32(r.data[r.pos:]))
			r.buf |= v << uint(32-r.bits)
			r.pos += 4
			r.bits += 32
		}
	} else {
		for r.bits <= 16 && r.pos+2 <= len(r.data) {
			v := uint(r.data[r.pos])<<8 | uint(r.data[r.pos+1])
			r.buf |= v << uint(16-r.bits)
			r.pos += 2
			r.bits += 16
		}
	}
	for r.bits <= wordBits-8 && r.pos < len(r.data) {
		r.buf |= uint(r.data[r.pos]) << uint(wordBits-8-r.bits)
		r.pos++
		r.bits += 8
	}
}

func (r *msbBitReader) readBit() (int, error) {
	if r.bits == 0 {
		r.refill()
		if r.bits == 0 {
			return 0, binutil.ErrUnexpectedEOF
		}
	}
	bit := int(r.buf >> (wordBits - 1))
	r.buf <<= 1
	r.bits--
	return bit, nil
}

func (r *msbBitReader) readBits(n int) (int, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > 32 {
		return 0, fmt.Errorf("cbg: invalid bit count %d", n)
	}
	if wordBits == 32 && n > 24 {
		hi, err := r.readBits(n - 16)
		if err != nil {
			return 0, err
		}
		lo, err := r.readBits(16)
		if err != nil {
			return 0, err
		}
		return (hi << 16) | lo, nil
	}
	if r.bits < n {
		r.refill()
		if r.bits < n {
			return 0, binutil.ErrUnexpectedEOF
		}
	}
	v := int(r.buf >> uint(wordBits-n))
	r.buf <<= uint(n)
	r.bits -= n
	return v, nil
}

func (r *msbBitReader) alignByte() {
	if skip := r.bits & 7; skip != 0 {
		r.buf <<= uint(skip)
		r.bits -= skip
	}
}

// msbBitWriter writes bits in big-endian bit order.
type msbBitWriter struct {
	buf      *bytes.Buffer
	cur      byte
	freeBits uint8
}

func newMsbBitWriter(buf *bytes.Buffer) *msbBitWriter {
	return &msbBitWriter{buf: buf, freeBits: 8}
}

func (w *msbBitWriter) write(value uint32, bitCount int) {
	for bitCount > 0 {
		chunk := int(w.freeBits)
		if bitCount < chunk {
			chunk = bitCount
		}
		mask := uint32((1 << chunk) - 1)
		bitCount -= chunk
		w.freeBits -= uint8(chunk)
		w.cur |= byte(((value >> uint(bitCount)) & mask) << w.freeBits)
		if w.freeBits == 0 {
			w.buf.WriteByte(w.cur)
			w.cur = 0
			w.freeBits = 8
		}
	}
}

func (w *msbBitWriter) finish() []byte {
	if w.freeBits != 8 {
		w.buf.WriteByte(w.cur)
		w.cur = 0
		w.freeBits = 8
	}
	return w.buf.Bytes()
}

// ===================== CBG Version 1 (Huffman + RLE) =====================

type huffmanCode struct {
	bits     uint32
	bitCount int
	weight   uint32
}

type huffmanNode struct {
	isLeaf bool
	weight uint32
	value  int
	left   int
	right  int
	order  int
}

type huffmanTree struct {
	nodes []huffmanNode
	codes [256]huffmanCode
	lut   [huffLutSize]uint32
	root  int
}

func buildHuffmanTree(frequencies [256]uint32) *huffmanTree {
	tree := &huffmanTree{root: -1}
	tree.nodes = make([]huffmanNode, 0, 512)

	var leaves [256]int
	leafCount := 0
	for sym := 0; sym < 256; sym++ {
		if frequencies[sym] == 0 {
			continue
		}
		tree.nodes = append(tree.nodes, huffmanNode{
			isLeaf: true,
			weight: frequencies[sym],
			value:  sym,
			order:  sym,
		})
		leaves[leafCount] = len(tree.nodes) - 1
		leafCount++
	}
	if leafCount == 0 {
		return nil
	}

	// Sort initial leaves once by (weight, order).
	leafSlice := leaves[:leafCount]
	sort.Slice(leafSlice, func(i, j int) bool {
		a := &tree.nodes[leafSlice[i]]
		b := &tree.nodes[leafSlice[j]]
		if a.weight != b.weight {
			return a.weight < b.weight
		}
		return a.order < b.order
	})

	// Two-queue merge: merged internal nodes have non-decreasing weight and
	// strictly increasing order, producing the exact same tree in O(N).
	var merged [256]int
	lHead, mHead, mTail := 0, 0, 0
	popMin := func() int {
		if lHead < leafCount && mHead < mTail {
			a := &tree.nodes[leafSlice[lHead]]
			b := &tree.nodes[merged[mHead]]
			if a.weight < b.weight || (a.weight == b.weight && a.order < b.order) {
				idx := leafSlice[lHead]
				lHead++
				return idx
			}
			idx := merged[mHead]
			mHead++
			return idx
		}
		if lHead < leafCount {
			idx := leafSlice[lHead]
			lHead++
			return idx
		}
		idx := merged[mHead]
		mHead++
		return idx
	}

	nextOrder := 256
	for (leafCount - lHead) + (mTail - mHead) > 1 {
		left := popMin()
		right := popMin()
		parent := huffmanNode{
			isLeaf: false,
			weight: tree.nodes[left].weight + tree.nodes[right].weight,
			left:   left,
			right:  right,
			order:  nextOrder,
		}
		nextOrder++
		tree.nodes = append(tree.nodes, parent)
		merged[mTail] = len(tree.nodes) - 1
		mTail++
	}
	tree.root = popMin()

	var assign func(nodeIndex int, bits uint32, bitCount int)
	assign = func(nodeIndex int, bits uint32, bitCount int) {
		node := &tree.nodes[nodeIndex]
		if node.isLeaf {
			tree.codes[node.value] = huffmanCode{
				bits:     bits,
				bitCount: bitCount,
				weight:   node.weight,
			}
			return
		}
		assign(node.left, bits<<1, bitCount+1)
		assign(node.right, (bits<<1)|1, bitCount+1)
	}
	assign(tree.root, 0, 0)

	if !tree.nodes[tree.root].isLeaf {
		var fillLut func(nodeIdx int, code uint32, depth int)
		fillLut = func(nodeIdx int, code uint32, depth int) {
			if nodeIdx < 0 {
				shift := huffLutBits - depth
				start := int(code << shift)
				end := start + (1 << shift)
				for i := start; i < end; i++ {
					tree.lut[i] = huffLutInvalid
				}
				return
			}
			node := &tree.nodes[nodeIdx]
			if node.isLeaf {
				shift := huffLutBits - depth
				start := int(code << shift)
				end := start + (1 << shift)
				entry := (uint32(depth) << 16) | uint32(node.value)
				for i := start; i < end; i++ {
					tree.lut[i] = entry
				}
				return
			}
			if depth == huffLutBits {
				tree.lut[code] = huffLutContinue | uint32(nodeIdx)
				return
			}
			fillLut(node.left, code<<1, depth+1)
			fillLut(node.right, (code<<1)|1, depth+1)
		}
		fillLut(tree.root, 0, 0)
	}

	return tree
}

func huffmanDecode(bitstream []byte, outputSize int, tree *huffmanTree) ([]byte, error) {
	if outputSize < 0 {
		return nil, fmt.Errorf("cbg: invalid decode size")
	}
	return huffmanDecodeInto(bitstream, outputSize, tree, make([]byte, outputSize))
}

func huffmanDecodeInto(bitstream []byte, outputSize int, tree *huffmanTree, out []byte) ([]byte, error) {
	if outputSize < 0 {
		return nil, fmt.Errorf("cbg: invalid decode size")
	}
	if len(out) < outputSize {
		out = make([]byte, outputSize)
	} else {
		out = out[:outputSize]
	}
	if outputSize == 0 {
		return out, nil
	}
	if tree.nodes[tree.root].isLeaf {
		val := byte(tree.nodes[tree.root].value)
		for i := range out {
			out[i] = val
		}
		return out, nil
	}

	nodes := tree.nodes
	lut := &tree.lut
	srcLen := len(bitstream)
	srcPos := 0
	bitPos := 0
	pos := 0

	if wordBits == 64 {
		// Variant-4 batch decode: 1 big-endian uint64 load yields >= 57 valid bits,
		// decoding up to 5 symbols per load (5 * 11 = 55 <= 57) with no inner refill check.
		for pos+5 <= outputSize && srcPos+8 <= srcLen {
			bitBuf := binary.BigEndian.Uint64(bitstream[srcPos:]) << uint(bitPos)
			consumed := bitPos

			e0 := lut[bitBuf>>(64-huffLutBits)]
			if e0 < huffLutContinue {
				l0 := int(e0 >> 16)
				bitBuf <<= uint(l0)
				consumed += l0
				e1 := lut[bitBuf>>(64-huffLutBits)]
				if e1 < huffLutContinue {
					l1 := int(e1 >> 16)
					bitBuf <<= uint(l1)
					consumed += l1
					e2 := lut[bitBuf>>(64-huffLutBits)]
					if e2 < huffLutContinue {
						l2 := int(e2 >> 16)
						bitBuf <<= uint(l2)
						consumed += l2
						e3 := lut[bitBuf>>(64-huffLutBits)]
						if e3 < huffLutContinue {
							l3 := int(e3 >> 16)
							bitBuf <<= uint(l3)
							consumed += l3
							e4 := lut[bitBuf>>(64-huffLutBits)]
							if e4 < huffLutContinue {
								l4 := int(e4 >> 16)
								consumed += l4
								dst := out[pos : pos+5]
								dst[0] = byte(e0)
								dst[1] = byte(e1)
								dst[2] = byte(e2)
								dst[3] = byte(e3)
								dst[4] = byte(e4)
								pos += 5
								srcPos += consumed >> 3
								bitPos = consumed & 7
								continue
							}
							dst := out[pos : pos+4]
							dst[0] = byte(e0)
							dst[1] = byte(e1)
							dst[2] = byte(e2)
							dst[3] = byte(e3)
							pos += 4
						} else {
							dst := out[pos : pos+3]
							dst[0] = byte(e0)
							dst[1] = byte(e1)
							dst[2] = byte(e2)
							pos += 3
						}
					} else {
						out[pos] = byte(e0)
						out[pos+1] = byte(e1)
						pos += 2
					}
				} else {
					out[pos] = byte(e0)
					pos++
				}
			}

			// Slow path for a code longer than huffLutBits starting at (srcPos, consumed).
			srcPos += consumed >> 3
			bitPos = consumed & 7
			if srcPos+8 > srcLen {
				break
			}
			slowBuf := binary.BigEndian.Uint64(bitstream[srcPos:]) << uint(bitPos)
			entry := lut[slowBuf>>(64-huffLutBits)]
			var idx int
			var bitsUsed int
			if entry == huffLutInvalid {
				idx = tree.root
			} else {
				slowBuf <<= huffLutBits
				bitsUsed = huffLutBits
				idx = int(entry & 0x7FFFFFFF)
			}
			// Walk remaining bits using slowBuf while bits remain (up to 64-bitPos >= 57).
			avail := 64 - bitPos - bitsUsed
			for !nodes[idx].isLeaf {
				if avail == 0 {
					total := bitPos + bitsUsed
					srcPos += total >> 3
					bitPos = total & 7
					if srcPos >= srcLen {
						return nil, fmt.Errorf("cbg: huffman decode truncated: %w", binutil.ErrUnexpectedEOF)
					}
					slowBuf = uint64(bitstream[srcPos]) << (56 + uint(bitPos))
					avail = 8 - bitPos
					bitsUsed = 0
				}
				bit := slowBuf >> 63
				slowBuf <<= 1
				bitsUsed++
				avail--
				if bit == 0 {
					idx = nodes[idx].left
				} else {
					idx = nodes[idx].right
				}
				if idx < 0 {
					return nil, fmt.Errorf("cbg: invalid huffman branch")
				}
			}
			out[pos] = byte(nodes[idx].value)
			pos++
			total := bitPos + bitsUsed
			srcPos += total >> 3
			bitPos = total & 7
		}
	} else {
		// 32-bit fast path: keep bit state in local 32-bit registers to minimize register pressure.
		var bitBuf uint
		bitCount := 0
		for pos < outputSize && srcPos+4 <= srcLen {
			if bitCount < huffLutBits {
				v := uint(bitstream[srcPos])<<8 | uint(bitstream[srcPos+1])
				bitBuf |= v << uint(16-bitCount)
				srcPos += 2
				bitCount += 16
			}
			entry := lut[bitBuf>>(wordBits-huffLutBits)]
			if entry < huffLutContinue {
				codeLen := int(entry >> 16)
				bitBuf <<= uint(codeLen)
				bitCount -= codeLen
				out[pos] = byte(entry)
				pos++
				continue
			}

			var idx int
			if entry == huffLutInvalid {
				idx = tree.root
			} else {
				bitBuf <<= huffLutBits
				bitCount -= huffLutBits
				idx = int(entry & 0x7FFFFFFF)
			}
			for !nodes[idx].isLeaf {
				if bitCount == 0 {
					if srcPos >= srcLen {
						return nil, fmt.Errorf("cbg: huffman decode truncated: %w", binutil.ErrUnexpectedEOF)
					}
					bitBuf = uint(bitstream[srcPos]) << (wordBits - 8)
					srcPos++
					bitCount = 8
				}
				bit := bitBuf >> (wordBits - 1)
				bitBuf <<= 1
				bitCount--
				if bit == 0 {
					idx = nodes[idx].left
				} else {
					idx = nodes[idx].right
				}
				if idx < 0 {
					return nil, fmt.Errorf("cbg: invalid huffman branch")
				}
			}
			out[pos] = byte(nodes[idx].value)
			pos++
		}
		srcPos = srcPos - ((bitCount + 7) >> 3)
		bitPos = (8 - (bitCount & 7)) & 7
	}

	// Safe tail path near end of bitstream.
	reader := msbBitReader{data: bitstream, pos: srcPos}
	reader.refill()
	if bitPos > 0 {
		reader.buf <<= uint(bitPos)
		reader.bits -= bitPos
	}
	for pos < outputSize {
		if reader.bits < huffLutBits {
			reader.refill()
		}
		entry := lut[reader.buf>>(wordBits-huffLutBits)]
		if entry < huffLutContinue {
			codeLen := int(entry >> 16)
			if reader.bits < codeLen {
				return nil, fmt.Errorf("cbg: huffman decode truncated: %w", binutil.ErrUnexpectedEOF)
			}
			reader.buf <<= uint(codeLen)
			reader.bits -= codeLen
			out[pos] = byte(entry)
			pos++
			continue
		}

		var idx int
		if entry == huffLutInvalid {
			idx = tree.root
		} else {
			if reader.bits < huffLutBits {
				return nil, fmt.Errorf("cbg: huffman decode truncated: %w", binutil.ErrUnexpectedEOF)
			}
			reader.buf <<= huffLutBits
			reader.bits -= huffLutBits
			idx = int(entry & 0x7FFFFFFF)
		}
		for !nodes[idx].isLeaf {
			bit, err := reader.readBit()
			if err != nil {
				return nil, fmt.Errorf("cbg: huffman decode truncated: %w", err)
			}
			if bit == 0 {
				idx = nodes[idx].left
			} else {
				idx = nodes[idx].right
			}
			if idx < 0 {
				return nil, fmt.Errorf("cbg: invalid huffman branch")
			}
		}
		out[pos] = byte(nodes[idx].value)
		pos++
	}
	return out, nil
}

func huffmanEncode(input []byte, tree *huffmanTree) []byte {
	buf := &bytes.Buffer{}
	writer := newMsbBitWriter(buf)
	for _, v := range input {
		code := tree.codes[v]
		writer.write(code.bits, code.bitCount)
	}
	return writer.finish()
}

func readFrequencies(data []byte) ([256]uint32, error) {
	var freqs [256]uint32
	pos := 0
	n := len(data)
	for i := range freqs {
		var v uint32
		var shift uint32
		for {
			if pos >= n {
				return freqs, fmt.Errorf("cbg: failed to read frequency %d: %w", i, binutil.ErrUnexpectedEOF)
			}
			b := data[pos]
			pos++
			v |= uint32(b&0x7F) << shift
			if b&0x80 == 0 {
				break
			}
			shift += 7
			if shift >= 32 {
				return freqs, fmt.Errorf("cbg: failed to read frequency %d: %w", i, binutil.ErrVarIntTooLong)
			}
		}
		freqs[i] = v
	}
	return freqs, nil
}

func reverseAverageSampling(pixels []byte, width, height, channels uint32) {
	if len(pixels) == 0 || width == 0 || height == 0 {
		return
	}
	w := int(width)
	h := int(height)
	ch := int(channels)
	stride := w * ch

	switch ch {
	case 4:
		row0 := pixels[:stride]
		b, g, r, a := row0[0], row0[1], row0[2], row0[3]
		for i := 4; i < stride; i += 4 {
			b += row0[i+0]
			g += row0[i+1]
			r += row0[i+2]
			a += row0[i+3]
			row0[i+0], row0[i+1], row0[i+2], row0[i+3] = b, g, r, a
		}
		for y := 1; y < h; y++ {
			rowOff := y * stride
			prev := pixels[rowOff-stride : rowOff]
			cur := pixels[rowOff : rowOff+stride]
			_ = prev[stride-1]
			_ = cur[stride-1]

			b = cur[0] + prev[0]
			g = cur[1] + prev[1]
			r = cur[2] + prev[2]
			a = cur[3] + prev[3]
			cur[0], cur[1], cur[2], cur[3] = b, g, r, a

			for i := 4; i < stride; i += 4 {
				b = cur[i+0] + byte((uint32(b)+uint32(prev[i+0]))>>1)
				g = cur[i+1] + byte((uint32(g)+uint32(prev[i+1]))>>1)
				r = cur[i+2] + byte((uint32(r)+uint32(prev[i+2]))>>1)
				a = cur[i+3] + byte((uint32(a)+uint32(prev[i+3]))>>1)
				cur[i+0], cur[i+1], cur[i+2], cur[i+3] = b, g, r, a
			}
		}

	case 3:
		row0 := pixels[:stride]
		b, g, r := row0[0], row0[1], row0[2]
		for i := 3; i < stride; i += 3 {
			b += row0[i+0]
			g += row0[i+1]
			r += row0[i+2]
			row0[i+0], row0[i+1], row0[i+2] = b, g, r
		}
		for y := 1; y < h; y++ {
			rowOff := y * stride
			prev := pixels[rowOff-stride : rowOff]
			cur := pixels[rowOff : rowOff+stride]
			_ = prev[stride-1]
			_ = cur[stride-1]

			b = cur[0] + prev[0]
			g = cur[1] + prev[1]
			r = cur[2] + prev[2]
			cur[0], cur[1], cur[2] = b, g, r

			for i := 3; i < stride; i += 3 {
				b = cur[i+0] + byte((uint32(b)+uint32(prev[i+0]))>>1)
				g = cur[i+1] + byte((uint32(g)+uint32(prev[i+1]))>>1)
				r = cur[i+2] + byte((uint32(r)+uint32(prev[i+2]))>>1)
				cur[i+0], cur[i+1], cur[i+2] = b, g, r
			}
		}

	default:
		for x := 1; x < w; x++ {
			idx := x * ch
			for c := 0; c < ch; c++ {
				pixels[idx+c] += pixels[idx-ch+c]
			}
		}
		for y := 1; y < h; y++ {
			rowOff := y * stride
			for c := 0; c < ch; c++ {
				pixels[rowOff+c] += pixels[rowOff-stride+c]
			}
			for x := 1; x < w; x++ {
				idx := rowOff + x*ch
				for c := 0; c < ch; c++ {
					left := pixels[idx-ch+c]
					above := pixels[idx-stride+c]
					pixels[idx+c] += byte((int(left) + int(above)) >> 1)
				}
			}
		}
	}
}

func unpackPixels(packed []byte, width, height, channels uint32) *RasterImage {
	pixelCount := int(width) * int(height)

	// Fast path: 4-channel BGRA32 needs no allocation or copy.
	if channels == 4 {
		hasAlpha := false
		for i := 3; i < len(packed); i += 4 {
			if packed[i] != 0xFF {
				hasAlpha = true
				break
			}
		}
		return &RasterImage{
			Width:    width,
			Height:   height,
			HasAlpha: hasAlpha,
			Pixels:   packed,
		}
	}

	pixels := make([]uint8, pixelCount*4)
	if pixelCount > 0 {
		_ = pixels[pixelCount*4-1]
		switch channels {
		case 3:
			_ = packed[pixelCount*3-1]
			src := 0
			for dst := 0; dst < pixelCount*4; dst += 4 {
				pixels[dst+0] = packed[src+0]
				pixels[dst+1] = packed[src+1]
				pixels[dst+2] = packed[src+2]
				pixels[dst+3] = 0xFF
				src += 3
			}
		case 2:
			_ = packed[pixelCount*2-1]
			src := 0
			for dst := 0; dst < pixelCount*4; dst += 4 {
				pixels[dst+0] = packed[src+0]
				pixels[dst+1] = packed[src+1]
				pixels[dst+2] = 0
				pixels[dst+3] = 0xFF
				src += 2
			}
		case 1:
			_ = packed[pixelCount-1]
			for i := 0; i < pixelCount; i++ {
				v := packed[i]
				dst := i * 4
				pixels[dst+0] = v
				pixels[dst+1] = v
				pixels[dst+2] = v
				pixels[dst+3] = 0xFF
			}
		}
	}

	return &RasterImage{
		Width:    width,
		Height:   height,
		HasAlpha: false,
		Pixels:   pixels,
	}
}

func decodeV1(hdr *cbgHeader, decrypted, compressed []byte) (*RasterImage, error) {
	if hdr.BitsPerPixel != 8 && hdr.BitsPerPixel != 16 && hdr.BitsPerPixel != 24 && hdr.BitsPerPixel != 32 {
		return nil, fmt.Errorf("cbg v1: unsupported bits per pixel %d", hdr.BitsPerPixel)
	}
	channels := hdr.BitsPerPixel / 8

	freqs, err := readFrequencies(decrypted)
	if err != nil {
		return nil, fmt.Errorf("cbg v1: %w", err)
	}
	tree := buildHuffmanTree(freqs)
	if tree == nil {
		return nil, fmt.Errorf("cbg v1: failed to build huffman tree")
	}

	rleSize := int(hdr.IntermediateLength)
	rleBuf := getRleScratch(rleSize)
	defer putRleScratch(rleBuf)

	rleData, err := huffmanDecodeInto(compressed, rleSize, tree, rleBuf)
	if err != nil {
		return nil, fmt.Errorf("cbg v1: huffman decode failed: %w", err)
	}

	expectedPacked := int(hdr.Width) * int(hdr.Height) * int(channels)
	packed, err := codec.DecodeRLE(rleData, expectedPacked)
	if err != nil {
		return nil, fmt.Errorf("cbg v1: RLE decode failed: %w", err)
	}

	reverseAverageSampling(packed, uint32(hdr.Width), uint32(hdr.Height), channels)
	return unpackPixels(packed, uint32(hdr.Width), uint32(hdr.Height), channels), nil
}

// ===================== CBG Version 2 (DCT-based) =====================

var kDctBasisTable = [64]float32{
	1.00000000, 1.38703990, 1.30656302, 1.17587554, 1.00000000, 0.78569496, 0.54119611, 0.27589938,
	1.38703990, 1.92387950, 1.81225491, 1.63098633, 1.38703990, 1.08979023, 0.75066054, 0.38268343,
	1.30656302, 1.81225491, 1.70710683, 1.53635550, 1.30656302, 1.02655995, 0.70710677, 0.36047992,
	1.17587554, 1.63098633, 1.53635550, 1.38268340, 1.17587554, 0.92387950, 0.63637930, 0.32442334,
	1.00000000, 1.38703990, 1.30656302, 1.17587554, 1.00000000, 0.78569496, 0.54119611, 0.27589938,
	0.78569496, 1.08979023, 1.02655995, 0.92387950, 0.78569496, 0.61731654, 0.42521504, 0.21677275,
	0.54119611, 0.75066054, 0.70710677, 0.63637930, 0.54119611, 0.42521504, 0.29289323, 0.14931567,
	0.27589938, 0.38268343, 0.36047992, 0.32442334, 0.27589938, 0.21677275, 0.14931567, 0.07612047,
}

var kBlockFillOrder = [64]uint8{
	0, 1, 8, 16, 9, 2, 3, 10, 17, 24, 32, 25, 18, 11, 4, 5,
	12, 19, 26, 33, 40, 48, 41, 34, 27, 20, 13, 6, 7, 14, 21, 28,
	35, 42, 49, 56, 57, 50, 43, 36, 29, 22, 15, 23, 30, 37, 44, 51,
	58, 59, 52, 45, 38, 31, 39, 46, 53, 60, 61, 54, 47, 55, 62, 63,
}

type huffmanTreeV2 struct {
	nodes []huffmanNodeV2
	lut   [huffLutSize]uint32
}

type huffmanNodeV2 struct {
	valid    bool
	isParent bool
	weight   uint32
	left     int
	right    int
}

func newHuffmanTreeV2(weights []uint32) *huffmanTreeV2 {
	tree := &huffmanTreeV2{}
	tree.nodes = make([]huffmanNodeV2, 0, len(weights)*2)
	var rootWeight uint32
	for _, w := range weights {
		tree.nodes = append(tree.nodes, huffmanNodeV2{
			valid:  w != 0,
			weight: w,
		})
		rootWeight += w
	}
	if rootWeight == 0 {
		return nil
	}

	for {
		var combined uint32
		children := [2]int{-1, -1}
		for c := 0; c < 2; c++ {
			minW := ^uint32(0)
			idx := -1
			n := 0
			for ; n < len(tree.nodes); n++ {
				if tree.nodes[n].valid {
					minW = tree.nodes[n].weight
					idx = n
					n++
					break
				}
			}
			if n < c+1 {
				n = c + 1
			}
			for ; n < len(tree.nodes); n++ {
				if tree.nodes[n].valid && tree.nodes[n].weight < minW {
					minW = tree.nodes[n].weight
					idx = n
				}
			}
			if idx >= 0 {
				tree.nodes[idx].valid = false
				combined += tree.nodes[idx].weight
				children[c] = idx
			}
		}
		tree.nodes = append(tree.nodes, huffmanNodeV2{
			valid:    true,
			isParent: true,
			weight:   combined,
			left:     children[0],
			right:    children[1],
		})
		if combined >= rootWeight {
			break
		}
	}

	// Build read-only fast lookup table over the finished tree.
	rootIdx := len(tree.nodes) - 1
	var fillLut func(nodeIdx int, code uint32, depth int)
	fillLut = func(nodeIdx int, code uint32, depth int) {
		if nodeIdx < 0 {
			shift := huffLutBits - depth
			start := int(code << shift)
			end := start + (1 << shift)
			for i := start; i < end; i++ {
				tree.lut[i] = huffLutInvalid
			}
			return
		}
		node := &tree.nodes[nodeIdx]
		if !node.isParent {
			shift := huffLutBits - depth
			start := int(code << shift)
			end := start + (1 << shift)
			entry := (uint32(depth) << 16) | uint32(nodeIdx)
			for i := start; i < end; i++ {
				tree.lut[i] = entry
			}
			return
		}
		if depth == huffLutBits {
			tree.lut[code] = huffLutContinue | uint32(nodeIdx)
			return
		}
		fillLut(node.left, code<<1, depth+1)
		fillLut(node.right, (code<<1)|1, depth+1)
	}
	fillLut(rootIdx, 0, 0)

	return tree
}

var (
	ycbcrF32    [256]float32
	ycbcrCrMulR [256]float32
	ycbcrCbMulG [256]float32
	ycbcrCrMulG [256]float32
	ycbcrCbMulB [256]float32
)

func init() {
	for i := 0; i < 256; i++ {
		f := float32(i)
		ycbcrF32[i] = f
		ycbcrCrMulR[i] = 1.402 * f
		ycbcrCbMulG[i] = 0.34414 * f
		ycbcrCrMulG[i] = 0.71414 * f
		ycbcrCbMulB[i] = 1.772 * f
	}
}

func (t *huffmanTreeV2) decodeToken(reader *msbBitReader) (int, error) {
	if reader.bits < huffLutBits {
		reader.refill()
	}
	entry := t.lut[reader.buf>>(wordBits-huffLutBits)]
	if entry < huffLutContinue {
		codeLen := int(entry >> 16)
		if reader.bits < codeLen {
			return 0, binutil.ErrUnexpectedEOF
		}
		reader.buf <<= uint(codeLen)
		reader.bits -= codeLen
		return int(entry & 0xFFFF), nil
	}

	var idx int
	if entry == huffLutInvalid {
		idx = len(t.nodes) - 1
	} else {
		if reader.bits < huffLutBits {
			return 0, binutil.ErrUnexpectedEOF
		}
		reader.buf <<= huffLutBits
		reader.bits -= huffLutBits
		idx = int(entry & 0x7FFFFFFF)
	}
	nodes := t.nodes
	for nodes[idx].isParent {
		bit, err := reader.readBit()
		if err != nil {
			return 0, err
		}
		if bit == 0 {
			idx = nodes[idx].left
		} else {
			idx = nodes[idx].right
		}
		if idx < 0 {
			return 0, fmt.Errorf("cbg v2: invalid huffman tree node")
		}
	}
	return idx, nil
}

func readWeightTableV2(data []byte, pos *int, count int) ([]uint32, error) {
	weights := make([]uint32, count)
	p := *pos
	n := len(data)
	for i := 0; i < count; i++ {
		var val uint32
		var shift uint32
		for {
			if p >= n {
				return nil, fmt.Errorf("cbg v2: unexpected end of weight table")
			}
			b := data[p]
			p++
			val |= uint32(b&0x7F) << shift
			if (b & 0x80) == 0 {
				break
			}
			shift += 7
			if shift >= 32 {
				return nil, fmt.Errorf("cbg v2: varint overflow in weight table")
			}
		}
		weights[i] = val
	}
	*pos = p
	return weights, nil
}

func floatToShort(f float32) int16 {
	a := 0x80 + (int(f) >> 3)
	if a <= 0 {
		return 0
	}
	if a <= 0xFF {
		return int16(a)
	}
	if a < 0x180 {
		return 0xFF
	}
	return 0
}

func floatToByte(f float32) uint8 {
	if f >= 255.0 {
		return 0xFF
	}
	if f <= 0.0 {
		return 0
	}
	return uint8(f)
}

func decodeDCT(channel int, data []int16, src int, dct *[2][64]float32, ycbcr *[64][3]int16, tmp *[8][8]float32) {
	d := 0
	if channel > 0 {
		d = 1
	}
	dt := &dct[d]
	blk := data[src : src+64]
	_ = blk[63]

	for i := 0; i < 8; i++ {
		b1 := blk[8+i]
		b2 := blk[16+i]
		b3 := blk[24+i]
		b4 := blk[32+i]
		b5 := blk[40+i]
		b6 := blk[48+i]
		b7 := blk[56+i]
		if (b1 | b2 | b3 | b4 | b5 | b6 | b7) == 0 {
			t := float32(blk[i]) * dt[i]
			tmp[0][i] = t
			tmp[1][i] = t
			tmp[2][i] = t
			tmp[3][i] = t
			tmp[4][i] = t
			tmp[5][i] = t
			tmp[6][i] = t
			tmp[7][i] = t
			continue
		}

		v1 := float32(blk[i]) * dt[i]
		v2 := float32(b1) * dt[8+i]
		v3 := float32(b2) * dt[16+i]
		v4 := float32(b3) * dt[24+i]
		v5 := float32(b4) * dt[32+i]
		v6 := float32(b5) * dt[40+i]
		v7 := float32(b6) * dt[48+i]
		v8 := float32(b7) * dt[56+i]

		v10 := v1 + v5
		v11 := v1 - v5
		v12 := v3 + v7
		v13 := (v3-v7)*1.414213562 - v12
		v3_ := v11 + v13
		v5_ := v11 - v13
		v7_ := v10 - v12
		v1_ := v10 + v12

		v14 := v2 + v8
		v15 := v2 - v8
		v16 := v6 + v4
		v17 := v6 - v4
		v8_ := v14 + v16
		v11_ := (v14 - v16) * 1.414213562
		v9 := (v17 + v15) * 1.847759065
		v10_ := 1.082392200*v15 - v9
		v13_ := -2.613125930*v17 + v9
		v6_ := v13_ - v8_
		v4_ := v11_ - v6_
		v2_ := v10_ + v4_

		tmp[0][i] = v1_ + v8_
		tmp[1][i] = v3_ + v6_
		tmp[2][i] = v5_ + v4_
		tmp[3][i] = v7_ - v2_
		tmp[4][i] = v7_ + v2_
		tmp[5][i] = v5_ - v4_
		tmp[6][i] = v3_ - v6_
		tmp[7][i] = v1_ - v8_
	}

	dst := 0
	for i := 0; i < 8; i++ {
		row := &tmp[i]
		v10 := row[0] + row[4]
		v11 := row[0] - row[4]
		v12 := row[2] + row[6]
		v13 := (row[2]-row[6])*1.414213562 - v12
		v14 := row[1] + row[7]
		v15 := row[1] - row[7]
		v16 := row[5] + row[3]
		v17 := row[5] - row[3]

		v1 := v10 + v12
		v7 := v10 - v12
		v3 := v11 + v13
		v5 := v11 - v13
		v8 := v14 + v16
		v11_ := (v14 - v16) * 1.414213562
		v9 := (v17 + v15) * 1.847759065
		v10_ := v9 - v15*1.082392200
		v13_ := v9 - v17*2.613125930
		v6 := v13_ - v8
		v4 := v11_ - v6
		v2 := v10_ - v4

		ycbcr[dst+0][channel] = floatToShort(v1 + v8)
		ycbcr[dst+1][channel] = floatToShort(v3 + v6)
		ycbcr[dst+2][channel] = floatToShort(v5 + v4)
		ycbcr[dst+3][channel] = floatToShort(v7 + v2)
		ycbcr[dst+4][channel] = floatToShort(v7 - v2)
		ycbcr[dst+5][channel] = floatToShort(v5 - v4)
		ycbcr[dst+6][channel] = floatToShort(v3 - v6)
		ycbcr[dst+7][channel] = floatToShort(v1 - v8)
		dst += 8
	}
}

func decodeRGBBlocks(blockData []byte, blockSize int, tree1, tree2 *huffmanTreeV2,
	dct *[2][64]float32, width int, output []uint8, dstOffset int, colorDataBuf *[]int16) error {
	if blockSize <= 0 {
		return nil
	}
	pos := 0
	blockCountVal := uint32(0)
	{
		var shift uint32
		for pos < blockSize {
			b := blockData[pos]
			pos++
			blockCountVal |= uint32(b&0x7F) << shift
			if (b & 0x80) == 0 {
				break
			}
			shift += 7
		}
	}
	if blockCountVal == 0 {
		return nil
	}

	var colorData []int16
	if uint32(cap(*colorDataBuf)) >= blockCountVal {
		colorData = (*colorDataBuf)[:blockCountVal]
		clear(colorData)
	} else {
		colorData = make([]int16, blockCountVal)
		*colorDataBuf = colorData
	}

	bits := newMsbBitReader(blockData[pos:blockSize])

	// Decode DC coefficients.
	acc := 0
	for i := uint32(0); i < blockCountVal; i += 64 {
		count, err := tree1.decodeToken(&bits)
		if err != nil {
			return fmt.Errorf("cbg v2: DC decode failed: %w", err)
		}
		if count != 0 {
			v, err := bits.readBits(count)
			if err != nil {
				return fmt.Errorf("cbg v2: DC bits failed: %w", err)
			}
			if v >= 0 && count > 0 && (v>>(count-1)) == 0 {
				v = ((-1 << count) | v) + 1
			}
			acc += v
		}
		colorData[i] = int16(acc)
	}

	// Align to byte boundary.
	bits.alignByte()

	// Decode AC coefficients.
	for i := uint32(0); i < blockCountVal; i += 64 {
		index := 1
		for index < 64 {
			code, err := tree2.decodeToken(&bits)
			if err != nil {
				return fmt.Errorf("cbg v2: AC decode failed: %w", err)
			}
			if code == 0 {
				break
			}
			if code == 0xF {
				index += 0x10
				continue
			}
			index += code & 0xF
			if index >= 64 {
				break
			}
			nbits := code >> 4
			v, err := bits.readBits(nbits)
			if err != nil {
				return fmt.Errorf("cbg v2: AC bits failed: %w", err)
			}
			if nbits != 0 && v >= 0 && (v>>(nbits-1)) == 0 {
				v = ((-1 << nbits) | v) + 1
			}
			colorData[i+uint32(kBlockFillOrder[index])] = int16(v)
			index++
		}
	}

	blockCountX := width / 8
	rowStride := width * 4
	blkDst := dstOffset
	var ycbcr [64][3]int16
	var tmp [8][8]float32
	for bx := 0; bx < blockCountX; bx++ {
		src := bx * 64
		decodeDCT(0, colorData, src, dct, &ycbcr, &tmp)
		src += width * 8
		decodeDCT(1, colorData, src, dct, &ycbcr, &tmp)
		src += width * 8
		decodeDCT(2, colorData, src, dct, &ycbcr, &tmp)

		rowBase := blkDst
		j := 0
		for y := 0; y < 8; y++ {
			row := output[rowBase : rowBase+32]
			_ = row[31]
			for x := 0; x < 32; x += 4 {
				cy := ycbcrF32[uint8(ycbcr[j][0])]
				cb := uint8(ycbcr[j][1])
				cr := uint8(ycbcr[j][2])
				j++
				r := cy + ycbcrCrMulR[cr] - 178.956
				g := cy - ycbcrCbMulG[cb] - ycbcrCrMulG[cr] + 135.95984
				b := cy + ycbcrCbMulB[cb] - 226.316
				row[x+0] = floatToByte(b)
				row[x+1] = floatToByte(g)
				row[x+2] = floatToByte(r)
				row[x+3] = 0xFF
			}
			rowBase += rowStride
		}
		blkDst += 32
	}
	return nil
}

func decodeAlphaV2(data []byte, size int, width int, output []uint8, outputSize int) {
	if size < 4 {
		return
	}
	marker := uint32(data[0]) | (uint32(data[1]) << 8) | (uint32(data[2]) << 16) | (uint32(data[3]) << 24)
	if marker != 1 {
		return
	}
	src := 4
	dst := 3
	ctl := 1 << 1
	for dst < outputSize && src < size {
		ctl >>= 1
		if ctl == 1 {
			if src >= size {
				break
			}
			ctl = int(data[src]) | 0x100
			src++
		}
		if ctl&1 != 0 {
			if src+1 >= size {
				break
			}
			v := int(data[src]) | (int(data[src+1]) << 8)
			src += 2
			xoff := v & 0x3F
			if xoff > 0x1F {
				xoff |= ^0x3F
			}
			yoff := (v >> 6) & 7
			if yoff != 0 {
				yoff |= ^7
			}
			count := ((v >> 9) & 0x7F) + 3
			ref := dst + (xoff+yoff*width)*4
			if ref >= dst {
				break
			}
			for i := 0; i < count && dst < outputSize; i++ {
				if ref >= 0 && ref < outputSize {
					output[dst] = output[ref]
				}
				ref += 4
				dst += 4
			}
		} else {
			if src >= size {
				break
			}
			output[dst] = data[src]
			src++
			dst += 4
		}
	}
}

func decodeV2(hdr *cbgHeader, decrypted, stream []byte) (*RasterImage, error) {
	if hdr.BitsPerPixel != 24 && hdr.BitsPerPixel != 32 {
		return nil, fmt.Errorf("cbg v2: unsupported bits per pixel %d (only 24/32 implemented)", hdr.BitsPerPixel)
	}
	if len(decrypted) < 0x80 {
		return nil, fmt.Errorf("cbg v2: encrypted data too short for DCT coefficients")
	}

	var dct [2][64]float32
	for i := 0; i < 0x80; i++ {
		dct[i>>6][i&0x3F] = float32(decrypted[i]) * kDctBasisTable[i&0x3F]
	}

	width := int(hdr.Width)
	height := int(hdr.Height)
	paddedW := (width + 7) & ^7
	paddedH := (height + 7) & ^7

	pos := 0
	baseOffset := 0

	weights1, err := readWeightTableV2(stream, &pos, 0x10)
	if err != nil {
		return nil, fmt.Errorf("cbg v2: %w", err)
	}
	weights2, err := readWeightTableV2(stream, &pos, 0xB0)
	if err != nil {
		return nil, fmt.Errorf("cbg v2: %w", err)
	}

	tree1 := newHuffmanTreeV2(weights1)
	tree2 := newHuffmanTreeV2(weights2)
	if tree1 == nil || tree2 == nil {
		return nil, fmt.Errorf("cbg v2: failed to build huffman trees")
	}

	yBlocks := paddedH / 8
	offsets := make([]int32, yBlocks+1)
	inputBase := (pos + (yBlocks+1)*4) - baseOffset
	for i := 0; i <= yBlocks; i++ {
		if pos+4 > len(stream) {
			return nil, fmt.Errorf("cbg v2: unexpected end reading block offsets")
		}
		off := int32(stream[pos]) | (int32(stream[pos+1]) << 8) |
			(int32(stream[pos+2]) << 16) | (int32(stream[pos+3]) << 24)
		offsets[i] = off - int32(inputBase)
		pos += 4
	}

	blockBase := stream[pos:]
	blockTotalSize := len(stream) - pos
	padSkip := ((paddedW >> 3) + 7) >> 3

	stripBytes := paddedW * 8 * 4
	output := make([]uint8, paddedW*paddedH*4)
	colorDataBuf := make([]int16, paddedW*8*3)

	for i := 0; i < yBlocks; i++ {
		dst := i * stripBytes
		blockOffset := int(offsets[i]) + padSkip
		nextOffset := blockTotalSize
		if i+1 < yBlocks {
			nextOffset = int(offsets[i+1])
		}
		if blockOffset < 0 || blockOffset >= blockTotalSize {
			fillFF(output[dst : dst+stripBytes])
			continue
		}
		blkLen := nextOffset - blockOffset
		if blkLen <= 0 {
			fillFF(output[dst : dst+stripBytes])
			continue
		}
		if err := decodeRGBBlocks(blockBase[blockOffset:blockOffset+blkLen], blkLen,
			tree1, tree2, &dct, paddedW, output, dst, &colorDataBuf); err != nil {
			return nil, err
		}
	}

	hasAlpha := false
	if hdr.BitsPerPixel == 32 {
		alphaOffset := int(offsets[yBlocks])
		if alphaOffset >= 0 && alphaOffset < blockTotalSize {
			decodeAlphaV2(blockBase[alphaOffset:], blockTotalSize-alphaOffset,
				paddedW, output, len(output))
			for pi := 3; pi < len(output); pi += 4 {
				if output[pi] != 0xFF {
					hasAlpha = true
					break
				}
			}
		}
	}

	if paddedW == width && paddedH == height {
		return &RasterImage{
			Width:    uint32(width),
			Height:   uint32(height),
			HasAlpha: hasAlpha,
			Pixels:   output,
		}, nil
	}

	img := &RasterImage{
		Width:    uint32(width),
		Height:   uint32(height),
		HasAlpha: hasAlpha,
		Pixels:   make([]uint8, width*height*4),
	}
	for y := 0; y < height; y++ {
		srcRow := y * paddedW * 4
		dstRow := y * width * 4
		copy(img.Pixels[dstRow:dstRow+width*4], output[srcRow:srcRow+width*4])
	}
	return img, nil
}

func fillFF(b []uint8) {
	for i := range b {
		b[i] = 0xFF
	}
}
