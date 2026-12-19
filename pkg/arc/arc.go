// Package arc implements reading and extracting BGI ARC archives.
package arc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/binutil"
)

const headerSize = 16

var (
	magicV1 = []byte("PackFile    ")
	magicV2 = []byte("BURIKO ARC20")
)

// Entry describes one file inside an ARC archive.
type Entry struct {
	RelativePath string
	Offset       uint32
	Size         uint32
}

// ArchiveInfo holds metadata of an ARC archive.
type ArchiveInfo struct {
	ArcPath string
	Version int // 1 or 2
	Entries []Entry
}

// Archive provides streaming, random-access reads over an open ARC file without
// loading the entire archive into memory. Read methods are safe for concurrent
// use by multiple goroutines.
type Archive struct {
	file       *os.File
	info       *ArchiveInfo
	baseOffset int64
	fileSize   int64
}

// EntryCallback is called for each successfully extracted entry.
// index is 1-based, total is the total number of entries.
type EntryCallback func(entry Entry, outputPath string, index, total int)

// IsBurikoArcFile reports whether path points to a supported ARC archive
// (either the v1 "PackFile" format or the v2 "BURIKO ARC20" format).
func IsBurikoArcFile(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	var hdr [headerSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false, nil // too small or unreadable -> not an arc
	}
	return isArcHeader(hdr[:]), nil
}

func isArcHeader(hdr []byte) bool {
	return len(hdr) >= headerSize &&
		(bytes.Equal(hdr[:len(magicV1)], magicV1) || bytes.Equal(hdr[:len(magicV2)], magicV2))
}

// OpenArchive opens an ARC archive and reads only its header and entry table.
// Callers must call Close when done.
func OpenArchive(path string) (*Archive, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	fileSize := st.Size()
	if fileSize < headerSize {
		f.Close()
		return nil, errors.New("arc: file too small for header")
	}

	var hdr [headerSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		f.Close()
		return nil, err
	}

	version, entryCount, entrySize, baseOffset, err := parseHeader(hdr[:], fileSize)
	if err != nil {
		f.Close()
		return nil, err
	}

	tableSize := int64(entryCount) * int64(entrySize)
	table := make([]byte, tableSize)
	if tableSize > 0 {
		if _, err := io.ReadFull(f, table); err != nil {
			f.Close()
			return nil, fmt.Errorf("arc: read entry table: %w", err)
		}
	}

	info, err := parseEntryTable(version, entryCount, table, baseOffset, fileSize)
	if err != nil {
		f.Close()
		return nil, err
	}
	info.ArcPath = path

	return &Archive{
		file:       f,
		info:       info,
		baseOffset: baseOffset,
		fileSize:   fileSize,
	}, nil
}

// Close closes the underlying archive file handle.
func (a *Archive) Close() error {
	if a == nil || a.file == nil {
		return nil
	}
	return a.file.Close()
}

// Info returns the parsed archive metadata.
func (a *Archive) Info() *ArchiveInfo {
	return a.info
}

// BaseOffset returns the byte offset where entry payloads start inside the file.
func (a *Archive) BaseOffset() int64 {
	return a.baseOffset
}

// ReadEntryInto reads entry e's raw bytes into dst (reusing its backing array
// if large enough) and returns the populated slice. Safe for concurrent calls.
func (a *Archive) ReadEntryInto(e Entry, dst []byte) ([]byte, error) {
	size := int64(e.Size)
	absOffset := a.baseOffset + int64(e.Offset)
	if absOffset < a.baseOffset || absOffset+size > a.fileSize {
		return nil, fmt.Errorf("arc: entry %q exceeds file bounds", e.RelativePath)
	}
	if size == 0 {
		return dst[:0], nil
	}
	if int64(cap(dst)) < size {
		dst = make([]byte, size)
	} else {
		dst = dst[:size]
	}
	if err := readFullAt(a.file, dst, absOffset); err != nil {
		return nil, fmt.Errorf("arc: read entry %q: %w", e.RelativePath, err)
	}
	return dst, nil
}

// ReadEntryBytes allocates a buffer and reads entry e's raw bytes.
// Safe for concurrent calls.
func (a *Archive) ReadEntryBytes(e Entry) ([]byte, error) {
	return a.ReadEntryInto(e, nil)
}

// ReadEntryPrefix reads up to len(dst) leading bytes of entry e without
// allocating or reading the entire entry payload. Safe for concurrent calls.
func (a *Archive) ReadEntryPrefix(e Entry, dst []byte) (int, error) {
	size := int64(e.Size)
	absOffset := a.baseOffset + int64(e.Offset)
	if absOffset < a.baseOffset || absOffset+size > a.fileSize {
		return 0, fmt.Errorf("arc: entry %q exceeds file bounds", e.RelativePath)
	}
	n := int64(len(dst))
	if n > size {
		n = size
	}
	if n <= 0 {
		return 0, nil
	}
	if err := readFullAt(a.file, dst[:n], absOffset); err != nil {
		return 0, fmt.Errorf("arc: read entry prefix %q: %w", e.RelativePath, err)
	}
	return int(n), nil
}

// NewEntrySectionReader returns a concurrency-safe io.SectionReader covering
// [offsetInEntry, offsetInEntry+length) inside entry e.
func (a *Archive) NewEntrySectionReader(e Entry, offsetInEntry, length int64) (*io.SectionReader, error) {
	size := int64(e.Size)
	if offsetInEntry < 0 || length < 0 || offsetInEntry+length > size {
		return nil, fmt.Errorf("arc: invalid section range [%d, +%d) for entry %q (size %d)",
			offsetInEntry, length, e.RelativePath, size)
	}
	absOffset := a.baseOffset + int64(e.Offset) + offsetInEntry
	if absOffset < a.baseOffset || absOffset+length > a.fileSize {
		return nil, fmt.Errorf("arc: entry %q exceeds file bounds", e.RelativePath)
	}
	return io.NewSectionReader(a.file, absOffset, length), nil
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) error {
	var read int
	for read < len(buf) {
		n, err := r.ReadAt(buf[read:], off+int64(read))
		read += n
		if err != nil {
			if errors.Is(err, io.EOF) && read == len(buf) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// ReadArcArchiveInfo reads the entry table of an ARC archive without loading
// entry payloads into memory.
func ReadArcArchiveInfo(path string) (*ArchiveInfo, error) {
	a, err := OpenArchive(path)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	return a.Info(), nil
}

// ExtractArcArchive extracts all entries from arcPath into outputDir using
// streaming reads instead of buffering the entire archive in memory.
// The optional callback is invoked after each successful entry.
func ExtractArcArchive(arcPath, outputDir string, cb EntryCallback) ([]string, error) {
	a, err := OpenArchive(arcPath)
	if err != nil {
		return nil, err
	}
	defer a.Close()

	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return nil, err
	}

	info := a.Info()
	createdDirs := map[string]struct{}{filepath.Clean(outputDir): {}}
	extracted := make([]string, 0, len(info.Entries))

	const maxReuseBuf = 4 * 1024 * 1024
	var buf []byte
	var streamBuf []byte

	for i, e := range info.Entries {
		outPath := filepath.Join(outputDir, e.RelativePath)
		parentDir := filepath.Dir(outPath)
		if _, ok := createdDirs[parentDir]; !ok {
			if err := os.MkdirAll(parentDir, 0o755); err != nil {
				return nil, err
			}
			createdDirs[parentDir] = struct{}{}
		}

		if int(e.Size) <= maxReuseBuf {
			var err error
			buf, err = a.ReadEntryInto(e, buf)
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(outPath, buf, 0o644); err != nil {
				return nil, err
			}
		} else {
			if streamBuf == nil {
				streamBuf = make([]byte, 256*1024)
			}
			absOffset := a.baseOffset + int64(e.Offset)
			if absOffset+int64(e.Size) > a.fileSize {
				return nil, fmt.Errorf("entry %d exceeds file bounds", i)
			}
			outFile, err := os.Create(outPath)
			if err != nil {
				return nil, err
			}
			sr := io.NewSectionReader(a.file, absOffset, int64(e.Size))
			_, copyErr := io.CopyBuffer(outFile, sr, streamBuf)
			closeErr := outFile.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
		}

		extracted = append(extracted, outPath)
		if cb != nil {
			cb(e, outPath, i+1, len(info.Entries))
		}
	}
	return extracted, nil
}

func parseHeader(hdr []byte, fileSize int64) (version int, entryCount uint32, entrySize int, baseOffset int64, err error) {
	if len(hdr) < headerSize {
		return 0, 0, 0, 0, errors.New("arc: file too small for header")
	}

	switch {
	case bytes.Equal(hdr[:len(magicV1)], magicV1):
		version = 1
	case bytes.Equal(hdr[:len(magicV2)], magicV2):
		version = 2
	default:
		return 0, 0, 0, 0, errors.New("arc: not a supported ARC archive")
	}

	entryCount = binutil.ReadU32LE(hdr, 12)
	entrySize = entrySizeForVersion(version)
	baseOffset = int64(headerSize) + int64(entryCount)*int64(entrySize)
	if baseOffset < headerSize || fileSize < baseOffset {
		return 0, 0, 0, 0, errors.New("arc: truncated entry table")
	}
	return version, entryCount, entrySize, baseOffset, nil
}

func parseArchive(data []byte) (*ArchiveInfo, error) {
	fileSize := int64(len(data))
	version, entryCount, _, baseOffset, err := parseHeader(data, fileSize)
	if err != nil {
		return nil, err
	}
	return parseEntryTable(version, entryCount, data[headerSize:baseOffset], baseOffset, fileSize)
}

func parseEntryTable(version int, entryCount uint32, table []byte, baseOffset, fileSize int64) (*ArchiveInfo, error) {
	entrySize := entrySizeForVersion(version)
	nameSize := nameSizeForVersion(version)
	offsetPos := offsetPosForVersion(version)
	sizePos := offsetPos + 4

	var sjisDec transform.Transformer
	entries := make([]Entry, 0, entryCount)

	for i := uint32(0); i < entryCount; i++ {
		off := int64(i) * int64(entrySize)
		entry := table[off : off+int64(entrySize)]

		name, err := decodeEntryNameWithDecoder(entry[:nameSize], &sjisDec)
		if err != nil {
			return nil, fmt.Errorf("arc: entry %d: %w", i, err)
		}
		rel, err := sanitizeRelativePath(name)
		if err != nil {
			return nil, fmt.Errorf("arc: entry %d: %w", i, err)
		}

		eOffset := binutil.ReadU32LE(entry, offsetPos)
		eSize := binutil.ReadU32LE(entry, sizePos)

		absOffset := baseOffset + int64(eOffset)
		if absOffset+int64(eSize) > fileSize {
			return nil, fmt.Errorf("arc: entry %d exceeds file bounds", i)
		}

		entries = append(entries, Entry{
			RelativePath: rel,
			Offset:       eOffset,
			Size:         eSize,
		})
	}

	return &ArchiveInfo{Version: version, Entries: entries}, nil
}

func entrySizeForVersion(version int) int {
	if version == 1 {
		return 32
	}
	return 128
}

func nameSizeForVersion(version int) int {
	if version == 1 {
		return 16
	}
	return 96
}

func offsetPosForVersion(version int) int {
	if version == 1 {
		return 16
	}
	return 96
}

func decodeEntryNameWithDecoder(b []byte, dec *transform.Transformer) (string, error) {
	n := bytes.IndexByte(b, 0)
	if n == -1 {
		n = len(b)
	}
	if n == 0 {
		return "", errors.New("empty name")
	}
	raw := b[:n]
	ascii := true
	for _, c := range raw {
		if c >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return string(raw), nil
	}
	if *dec == nil {
		*dec = japanese.ShiftJIS.NewDecoder()
	} else {
		(*dec).Reset()
	}
	decoded, _, err := transform.Bytes(*dec, raw)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func sanitizeRelativePath(name string) (string, error) {
	name = filepath.FromSlash(name)
	if filepath.IsAbs(name) {
		return "", errors.New("absolute path not allowed")
	}

	// Fast path for flat filenames without separators or traversal segments.
	if name != "" && !strings.ContainsAny(name, `/\`) && name != "." && name != ".." {
		return name, nil
	}

	parts := strings.Split(name, string(filepath.Separator))
	var clean []string
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", errors.New("path traversal not allowed")
		}
		clean = append(clean, p)
	}
	if len(clean) == 0 {
		return "", errors.New("empty path")
	}
	return filepath.Join(clean...), nil
}
