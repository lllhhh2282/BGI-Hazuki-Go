package codec

import (
	"bytes"
	"errors"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/binutil"
)

// ErrInvalidRLE is returned when RLE data is malformed.
var ErrInvalidRLE = errors.New("invalid RLE data")

// DecodeRLE decodes the CBG v1 RLE stream into a newly allocated slice.
// Format alternates: [nonzero_len:varint] [nonzero_bytes] [zero_len:varint] ...
func DecodeRLE(data []byte, expectedLen int) ([]byte, error) {
	if expectedLen < 0 {
		return nil, ErrInvalidRLE
	}
	return decodeRLECore(data, expectedLen, make([]byte, expectedLen), true)
}

// DecodeRLEInto decodes the CBG v1 RLE stream into dst (reusing its backing
// array if cap(dst) >= expectedLen) and only zeroes zero-run segments, avoiding
// full-buffer pre-zeroing when reusing a pooled buffer.
func DecodeRLEInto(data []byte, expectedLen int, dst []byte) ([]byte, error) {
	if expectedLen < 0 {
		return nil, ErrInvalidRLE
	}
	if cap(dst) < expectedLen {
		return decodeRLECore(data, expectedLen, make([]byte, expectedLen), true)
	}
	return decodeRLECore(data, expectedLen, dst[:expectedLen], false)
}

func decodeRLECore(data []byte, expectedLen int, out []byte, alreadyZeroed bool) ([]byte, error) {
	pos := 0
	dst := 0
	dataLen := len(data)

	for dst < expectedLen {
		var nonzeroLen uint32
		if pos >= dataLen {
			return nil, binutil.ErrUnexpectedEOF
		}
		b := data[pos]
		pos++
		if b < 0x80 {
			nonzeroLen = uint32(b)
		} else {
			nonzeroLen = uint32(b & 0x7F)
			shift := uint32(7)
			for {
				if pos >= dataLen {
					return nil, binutil.ErrUnexpectedEOF
				}
				b = data[pos]
				pos++
				nonzeroLen |= uint32(b&0x7F) << shift
				if b&0x80 == 0 {
					break
				}
				shift += 7
				if shift >= 32 {
					return nil, binutil.ErrVarIntTooLong
				}
			}
		}

		n := int(nonzeroLen)
		if n < 0 || n > expectedLen-dst {
			return nil, ErrInvalidRLE
		}
		if n > 0 {
			if pos+n > dataLen {
				return nil, binutil.ErrUnexpectedEOF
			}
			copy(out[dst:dst+n], data[pos:pos+n])
			pos += n
			dst += n
		}
		if dst >= expectedLen {
			break
		}

		var zeroLen uint32
		if pos >= dataLen {
			return nil, binutil.ErrUnexpectedEOF
		}
		b = data[pos]
		pos++
		if b < 0x80 {
			zeroLen = uint32(b)
		} else {
			zeroLen = uint32(b & 0x7F)
			shift := uint32(7)
			for {
				if pos >= dataLen {
					return nil, binutil.ErrUnexpectedEOF
				}
				b = data[pos]
				pos++
				zeroLen |= uint32(b&0x7F) << shift
				if b&0x80 == 0 {
					break
				}
				shift += 7
				if shift >= 32 {
					return nil, binutil.ErrVarIntTooLong
				}
			}
		}

		z := int(zeroLen)
		if z < 0 || z > expectedLen-dst {
			return nil, ErrInvalidRLE
		}
		if !alreadyZeroed && z > 0 {
			clear(out[dst : dst+z])
		}
		dst += z
	}
	return out, nil
}

// EncodeRLE encodes data using the CBG v1 RLE scheme.
// Only zero runs longer than 4 are compressed; shorter runs are kept as nonzero data.
func EncodeRLE(data []byte) []byte {
	const minZeroRun = 4
	var out bytes.Buffer
	i := 0
	for i < len(data) {
		if data[i] == 0 {
			// measure zero run
			j := i
			for j < len(data) && data[j] == 0 {
				j++
			}
			zeroRun := j - i
			if zeroRun > minZeroRun {
				binutil.WriteVarInt(&out, 0) // nonzero length 0
				binutil.WriteVarInt(&out, uint32(zeroRun))
				i = j
				continue
			}
		}
		// collect nonzero run
		j := i
		for j < len(data) {
			if data[j] == 0 {
				// check if it's worth splitting
				z := j
				for z < len(data) && data[z] == 0 {
					z++
				}
				if z-j > minZeroRun {
					break
				}
				j = z
				continue
			}
			j++
		}
		nonzeroRun := j - i
		binutil.WriteVarInt(&out, uint32(nonzeroRun))
		out.Write(data[i:j])
		i = j
	}
	return out.Bytes()
}
