package dsc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"
	"sort"
)

const (
	dscSymbolCount  = 512
	dscLiteralCount = 256
	dscDistanceBits = 12
	dscMinDistance  = 2
	dscMinMatchLen  = 3
	dscMaxMatchLen  = 257

	dscWordBits    = bits.UintSize
	dscLutBits     = 10
	dscLutSize     = 1 << dscLutBits
	dscLutContinue = uint32(0x80000000)
)

// dscNode is a node in the DSC Huffman tree.
type dscNode struct {
	hasChildren bool
	lookBehind  bool
	value       uint8
	children    [2]uint32
}

// msbBitReader reads bits in most-significant-bit-first order using a native-word
// left-aligned bit buffer.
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
	if dscWordBits == 64 {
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
	for r.bits <= dscWordBits-8 && r.pos < len(r.data) {
		r.buf |= uint(r.data[r.pos]) << uint(dscWordBits-8-r.bits)
		r.pos++
		r.bits += 8
	}
}

func (r *msbBitReader) readBit() (int, error) {
	if r.bits == 0 {
		r.refill()
		if r.bits == 0 {
			return 0, fmt.Errorf("unexpected end of DSC bitstream")
		}
	}
	bit := int(r.buf >> (dscWordBits - 1))
	r.buf <<= 1
	r.bits--
	return bit, nil
}

func (r *msbBitReader) readBits(n int) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > 32 {
		return 0, fmt.Errorf("invalid bit count %d", n)
	}
	if dscWordBits == 32 && n > 24 {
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
			return 0, fmt.Errorf("unexpected end of DSC bitstream")
		}
	}
	v := uint32(r.buf >> uint(dscWordBits-n))
	r.buf <<= uint(n)
	r.bits -= n
	return v, nil
}

// nextKeyByte advances the DSC LCG and returns one keystream byte.
func nextKeyByte(key *uint32) uint8 {
	v0 := uint32(20021) * (*key & 0xFFFF)
	v1 := *key >> 16
	v1 = v1*20021 + *key*346
	v1 = (v1 + (v0 >> 16)) & 0xFFFF
	*key = (v1 << 16) + (v0 & 0xFFFF) + 1
	return uint8(v1 & 0xFF)
}

// buildDscTree builds the Huffman tree used by DSC containers from code lengths.
func buildDscTree(lengths []uint8) ([1024]dscNode, error) {
	if len(lengths) != dscSymbolCount {
		return [1024]dscNode{}, fmt.Errorf("invalid DSC code length table size %d", len(lengths))
	}

	var nodes [1024]dscNode

	type entry struct {
		length uint32
		symbol uint32
	}
	var entriesBuf [dscSymbolCount]entry
	var counts [33]int
	entryCount := 0
	maxLen := uint8(0)
	for n := 0; n < dscSymbolCount; n++ {
		l := lengths[n]
		if l != 0 {
			entryCount++
			if l > maxLen {
				maxLen = l
			}
			if l <= 32 {
				counts[l]++
			}
		}
	}

	var entries []entry
	if maxLen <= 32 {
		// Stable counting sort by length; iterating symbols 0..511 preserves symbol order.
		var offsets [33]int
		total := 0
		for l := 1; l <= int(maxLen); l++ {
			offsets[l] = total
			total += counts[l]
		}
		for n := 0; n < dscSymbolCount; n++ {
			l := lengths[n]
			if l != 0 {
				idx := offsets[l]
				entriesBuf[idx] = entry{length: uint32(l), symbol: uint32(n)}
				offsets[l] = idx + 1
			}
		}
		entries = entriesBuf[:entryCount]
	} else {
		entries = entriesBuf[:0]
		for n := 0; n < dscSymbolCount; n++ {
			if lengths[n] != 0 {
				entries = append(entries, entry{length: uint32(lengths[n]), symbol: uint32(n)})
			}
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].length != entries[j].length {
				return entries[i].length < entries[j].length
			}
			return entries[i].symbol < entries[j].symbol
		})
	}

	var arr1 [1024]uint32
	var unk0 uint32 = 0x200
	var unk1 uint32 = 1
	var nodeIndex uint32 = 1
	var nodePtr uint32 = 0
	entryPos := 0

	for level := uint32(0); entryPos < len(entries); level++ {
		arr1Ptr := unk0
		arr1OldPtr := arr1Ptr
		groupCount := uint32(0)

		for {
			var current uint32
			if entryPos < len(entries) {
				current = entries[entryPos].length<<16 + entries[entryPos].symbol
			}
			if level != (current >> 16) {
				break
			}
			node := &nodes[arr1[nodePtr]]
			node.hasChildren = false
			node.lookBehind = (current & 0x100) != 0
			node.value = uint8(current & 0xFF)
			entryPos++
			nodePtr++
			groupCount++
		}

		nextWidth := 2 * (unk1 - groupCount)
		if groupCount < unk1 {
			unk1 -= groupCount
			for i := uint32(0); i < unk1; i++ {
				node := &nodes[arr1[nodePtr]]
				node.hasChildren = true
				for branch := 0; branch < 2; branch++ {
					arr1[arr1Ptr] = nodeIndex
					node.children[branch] = nodeIndex
					arr1Ptr++
					nodeIndex++
				}
				nodePtr++
			}
		}
		unk1 = nextWidth
		nodePtr = arr1OldPtr
		unk0 ^= 0x200
	}

	return nodes, nil
}

func buildDscLut(nodes *[1024]dscNode) [dscLutSize]uint32 {
	var lut [dscLutSize]uint32
	if !nodes[0].hasChildren {
		return lut
	}
	var fill func(nodeIdx uint32, code uint32, depth int)
	fill = func(nodeIdx uint32, code uint32, depth int) {
		n := &nodes[nodeIdx]
		if !n.hasChildren {
			shift := dscLutBits - depth
			start := int(code << shift)
			end := start + (1 << shift)
			val := (uint32(depth) << 16) | uint32(n.value)
			if n.lookBehind {
				val |= 0x100
			}
			for i := start; i < end; i++ {
				lut[i] = val
			}
			return
		}
		if depth == dscLutBits {
			lut[code] = dscLutContinue | nodeIdx
			return
		}
		fill(n.children[0], code<<1, depth+1)
		fill(n.children[1], (code<<1)|1, depth+1)
	}
	fill(0, 0, 0)
	return lut
}

// DecodeDscToCompiled decompresses a DSC container into raw compiled script bytes.
func DecodeDscToCompiled(input []byte) ([]byte, error) {
	if len(input) < len(dscMagic)+16 || !bytes.Equal(input[:len(dscMagic)], dscMagic) {
		return nil, errNotDscScript
	}

	key := readU32LE(input, 0x10)
	outputSize := readU32LE(input, 0x14)
	// 0x18..0x1F are reserved and ignored.

	if len(input) < 0x220 {
		return nil, fmt.Errorf("DSC input too short for code length table")
	}
	var lengths [dscSymbolCount]uint8
	for i := 0; i < dscSymbolCount; i++ {
		lengths[i] = input[0x20+i] - nextKeyByte(&key)
	}

	nodes, err := buildDscTree(lengths[:])
	if err != nil {
		return nil, err
	}

	output := make([]byte, outputSize)
	if outputSize == 0 {
		return output, nil
	}

	bitstream := input[0x220:]
	if !nodes[0].hasChildren {
		// Degenerate single-symbol tree.
		r := newMsbBitReader(bitstream)
		outPos := uint32(0)
		for outPos < outputSize {
			if nodes[0].lookBehind {
				offset, err := r.readBits(dscDistanceBits)
				if err != nil {
					return nil, fmt.Errorf("DSC distance bits truncated: %w", err)
				}
				rep := uint32(nodes[0].value) + dscMinDistance
				if outPos < offset+dscMinDistance {
					return nil, fmt.Errorf("DSC look-behind offset is invalid")
				}
				lb := outPos - offset - dscMinDistance
				for rep > 0 && outPos < outputSize {
					output[outPos] = output[lb]
					lb++
					outPos++
					rep--
				}
			} else {
				output[outPos] = nodes[0].value
				outPos++
			}
		}
		return output, nil
	}

	lut := buildDscLut(&nodes)
	r := newMsbBitReader(bitstream)
	outPos := uint32(0)

	for outPos < outputSize {
		if r.bits < dscLutBits {
			r.refill()
		}
		entry := lut[r.buf>>(dscWordBits-dscLutBits)]
		var lookBehind bool
		var val uint8
		if entry < dscLutContinue {
			codeLen := int(entry >> 16)
			if r.bits < codeLen {
				return nil, fmt.Errorf("DSC huffman decode truncated: unexpected end of DSC bitstream")
			}
			r.buf <<= uint(codeLen)
			r.bits -= codeLen
			lookBehind = (entry & 0x100) != 0
			val = uint8(entry)
		} else {
			if r.bits < dscLutBits {
				return nil, fmt.Errorf("DSC huffman decode truncated: unexpected end of DSC bitstream")
			}
			r.buf <<= dscLutBits
			r.bits -= dscLutBits
			nodeIndex := entry & 0x7FFFFFFF
			for nodes[nodeIndex].hasChildren {
				bit, err := r.readBit()
				if err != nil {
					return nil, fmt.Errorf("DSC huffman decode truncated: %w", err)
				}
				nodeIndex = nodes[nodeIndex].children[bit]
			}
			lookBehind = nodes[nodeIndex].lookBehind
			val = nodes[nodeIndex].value
		}

		if lookBehind {
			if r.bits < dscDistanceBits {
				r.refill()
				if r.bits < dscDistanceBits {
					return nil, fmt.Errorf("DSC distance bits truncated: unexpected end of DSC bitstream")
				}
			}
			offset := uint32(r.buf >> (dscWordBits - dscDistanceBits))
			r.buf <<= dscDistanceBits
			r.bits -= dscDistanceBits

			dist := offset + dscMinDistance
			if outPos < dist {
				return nil, fmt.Errorf("DSC look-behind offset is invalid")
			}
			rep := uint32(val) + dscMinDistance
			if rem := outputSize - outPos; rep > rem {
				rep = rem
			}
			lb := outPos - dist
			if dist >= rep {
				copy(output[outPos:outPos+rep], output[lb:lb+rep])
				outPos += rep
			} else {
				for i := uint32(0); i < rep; i++ {
					output[outPos+i] = output[lb+i]
				}
				outPos += rep
			}
		} else {
			output[outPos] = val
			outPos++
		}
	}

	return output, nil
}

func readU32LE(b []byte, offset int) uint32 {
	return uint32(b[offset]) | uint32(b[offset+1])<<8 | uint32(b[offset+2])<<16 | uint32(b[offset+3])<<24
}

func writeU32LE(b []byte, offset int, v uint32) {
	b[offset] = byte(v)
	b[offset+1] = byte(v >> 8)
	b[offset+2] = byte(v >> 16)
	b[offset+3] = byte(v >> 24)
}
