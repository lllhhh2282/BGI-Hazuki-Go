package dsc

import (
	"sort"

	"golang.org/x/text/transform"
)

// ExtractedEntryInfo accumulates classification results while scanning code.
type extractedEntryInfo struct {
	kind        TextKind
	comment     string
	codeOffsets []uint32
}

func toTextSlotMap(slots []TextSlot) map[uint32]TextSlot {
	m := make(map[uint32]TextSlot, len(slots))
	for _, slot := range slots {
		m[slot.Offset] = slot
	}
	return m
}

func checkFunction(code []byte, pos uint32, functionID uint32, relativeOffset int32) bool {
	if relativeOffset < 0 && uint32(-relativeOffset) > pos {
		return false
	}
	target := int64(pos) + int64(relativeOffset)
	if target < 0 || target+4 > int64(len(code)) {
		return false
	}
	return readU32LE(code, int(target)) == functionID
}

// ClassifyStringReference determines the role of a string pointer at code offset pos.
func ClassifyStringReference(code []byte, pos uint32, config ScriptConfig, textSlots map[uint32]TextSlot, decodeCodepage uint32) (TextKind, string, error) {
	enc, err := getEncoding(decodeCodepage)
	if err != nil {
		return Other, "OTHER", err
	}
	var scratch [256]byte
	buf := scratch[:]
	kind, comment := classifyStringReferenceFast(code, pos, config, textSlots, enc.NewDecoder(), &buf, nil)
	return kind, comment, nil
}

func classifyStringReferenceFast(code []byte, pos uint32, config ScriptConfig, textSlots map[uint32]TextSlot,
	dec transform.Transformer, scratch *[]byte, nameCache map[uint32]string) (TextKind, string) {
	opcode := readU32LE(code, int(pos)-4)
	if opcode == config.FileType {
		return File, "FILE"
	}
	if opcode != config.StringType {
		return Other, "OTHER"
	}

	if checkFunction(code, pos, config.TextFunction, config.NamePos) {
		return Name, "NAME"
	}
	if checkFunction(code, pos, config.TextFunction, config.TextPos) {
		comment := "TEXT"
		delta := config.TextPos - config.NamePos
		namePointerPos := int64(pos) + int64(delta)
		if namePointerPos >= 0 && namePointerPos+4 <= int64(len(code)) {
			nameDword := readU32LE(code, int(namePointerPos))
			if nameDword != 0 {
				nameOffset := nameDword - uint32(len(code))
				if nameCache != nil {
					if cached, ok := nameCache[nameOffset]; ok {
						return Text, cached
					}
				}
				if slot, ok := textSlots[nameOffset]; ok {
					nameText := decodeScriptBytesWithDecoder(slot.Bytes, dec, scratch)
					comment = "TEXT 【" + nameText + "】"
					if nameCache != nil {
						nameCache[nameOffset] = comment
					}
				}
			}
		}
		return Text, comment
	}
	if checkFunction(code, pos, config.RubyFunction, config.RubyKanjiPos) {
		return RubyKanji, "TEXT RUBY KANJI"
	}
	if checkFunction(code, pos, config.RubyFunction, config.RubyFuriganaPos) {
		return RubyFurigana, "TEXT RUBY FURIGANA"
	}
	if checkFunction(code, pos, config.BacklogFunction, config.BacklogPos) {
		return Backlog, "TEXT BACKLOG"
	}
	return Other, "OTHER"
}

func extractEntries(layout *ScriptLayout, decodeCodepage uint32) ([]TextEntry, error) {
	enc, err := getEncoding(decodeCodepage)
	if err != nil {
		return nil, err
	}
	dec := enc.NewDecoder()
	scratch := make([]byte, 512)
	nameCache := make(map[uint32]string, 32)

	textSlotMap := toTextSlotMap(layout.TextSlots)
	infoByOffset := make(map[uint32]*extractedEntryInfo, len(layout.TextSlots))
	codeBytes := layout.CodeBytes
	codeLen := uint32(len(codeBytes))

	for pos := uint32(4); pos+4 <= codeLen; pos += 4 {
		value := readU32LE(codeBytes, int(pos))
		if value < codeLen {
			continue
		}
		textOffset := value - codeLen
		if _, ok := textSlotMap[textOffset]; !ok {
			continue
		}

		kind, comment := classifyStringReferenceFast(codeBytes, pos, layout.Config, textSlotMap, dec, &scratch, nameCache)

		info, exists := infoByOffset[textOffset]
		if !exists {
			info = &extractedEntryInfo{kind: kind, comment: comment}
			infoByOffset[textOffset] = info
		} else if info.comment == "" || kindRank(kind) > kindRank(info.kind) {
			info.kind = kind
			info.comment = comment
		}
		info.codeOffsets = append(info.codeOffsets, pos)
	}

	offsets := make([]uint32, 0, len(infoByOffset))
	for offset := range infoByOffset {
		offsets = append(offsets, offset)
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })

	entries := make([]TextEntry, 0, len(offsets))
	index := uint32(1)
	for _, offset := range offsets {
		info := infoByOffset[offset]
		slot := textSlotMap[offset]
		originalText := decodeScriptBytesWithDecoder(slot.Bytes, dec, &scratch)
		entries = append(entries, TextEntry{
			Index:         index,
			TextOffset:    offset,
			Kind:          info.kind,
			Comment:       info.comment,
			CodeOffsets:   info.codeOffsets,
			OriginalBytes: slot.Bytes,
			OriginalText:  originalText,
		})
		index++
	}
	return entries, nil
}

// ExtractTextProject extracts all translatable strings from a script file.
func ExtractTextProject(scriptPath string, decodeCP, encodeCP uint32) (*TextProject, error) {
	layout, err := LoadScriptLayout(scriptPath)
	if err != nil {
		return nil, err
	}
	return ExtractTextProjectFromLayout(layout, decodeCP, encodeCP)
}

// ExtractTextProjectFromLayout extracts translatable strings from an already
// parsed compiled-script layout.
func ExtractTextProjectFromLayout(layout *ScriptLayout, decodeCP, encodeCP uint32) (*TextProject, error) {
	entries, err := extractEntries(layout, decodeCP)
	if err != nil {
		return nil, err
	}
	return &TextProject{
		ContainerKind:  layout.ContainerKind,
		DecodeCodepage: decodeCP,
		EncodeCodepage: encodeCP,
		Entries:        entries,
	}, nil
}
