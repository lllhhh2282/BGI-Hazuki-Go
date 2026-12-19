package dsc

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SaveTextProject writes a TextProject to a UTF-8-BOM .hazuki.txt file.
func SaveTextProject(project *TextProject, scriptPath, outputPath string) error {
	data, err := makeProjectBytes(project, scriptPath)
	if err != nil {
		return err
	}
	return os.WriteFile(outputPath, data, 0o644)
}

// LoadTextProject reads a .hazuki.txt project file.
func LoadTextProject(path string) (*TextProject, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	return parseProjectText(string(data))
}

func makeProjectBytes(project *TextProject, scriptPath string) ([]byte, error) {
	if project == nil {
		return nil, fmt.Errorf("nil project")
	}
	buf := make([]byte, 0, 256+len(project.Entries)*160)
	buf = append(buf, 0xEF, 0xBB, 0xBF)
	buf = append(buf, projectMagic...)
	buf = append(buf, '\n')
	buf = append(buf, "# script_name="...)
	buf = append(buf, filepath.Base(scriptPath)...)
	buf = append(buf, '\n')
	buf = append(buf, "# container="...)
	buf = append(buf, containerToString(project.ContainerKind)...)
	buf = append(buf, '\n')
	buf = append(buf, "# decode_cp="...)
	buf = strconv.AppendUint(buf, uint64(project.DecodeCodepage), 10)
	buf = append(buf, '\n')
	buf = append(buf, "# encode_cp="...)
	buf = strconv.AppendUint(buf, uint64(project.EncodeCodepage), 10)
	buf = append(buf, '\n', '\n')

	for i := range project.Entries {
		entry := &project.Entries[i]
		buf = append(buf, "[ENTRY]\nid="...)
		buf = appendUintPad4(buf, entry.Index)
		buf = append(buf, "\nkind="...)
		buf = append(buf, ToString(entry.Kind)...)
		buf = append(buf, "\ntext_offset="...)
		buf = appendHex8(buf, entry.TextOffset)
		buf = append(buf, "\ncode_offsets="...)
		for j, off := range entry.CodeOffsets {
			if j > 0 {
				buf = append(buf, ',')
			}
			buf = appendHex8(buf, off)
		}
		buf = append(buf, "\ncomment="...)
		buf = appendEscapedProjectText(buf, entry.Comment)
		buf = append(buf, "\nsrc="...)
		buf = appendEscapedProjectText(buf, entry.OriginalText)
		buf = append(buf, "\ndst="...)
		buf = appendEscapedProjectText(buf, entry.TranslationText)
		buf = append(buf, '\n', '\n')
	}
	return buf, nil
}

func appendUintPad4(buf []byte, v uint32) []byte {
	if v < 10000 {
		return append(buf,
			byte('0'+(v/1000)%10),
			byte('0'+(v/100)%10),
			byte('0'+(v/10)%10),
			byte('0'+v%10),
		)
	}
	return strconv.AppendUint(buf, uint64(v), 10)
}

func appendHex8(buf []byte, v uint32) []byte {
	return append(buf,
		hexDigitsUpper[(v>>28)&0xF],
		hexDigitsUpper[(v>>24)&0xF],
		hexDigitsUpper[(v>>20)&0xF],
		hexDigitsUpper[(v>>16)&0xF],
		hexDigitsUpper[(v>>12)&0xF],
		hexDigitsUpper[(v>>8)&0xF],
		hexDigitsUpper[(v>>4)&0xF],
		hexDigitsUpper[v&0xF],
	)
}

func appendEscapedProjectText(buf []byte, value string) []byte {
	start := 0
	for i := 0; i < len(value); i++ {
		var esc string
		switch value[i] {
		case '\\':
			esc = "\\\\"
		case '\n':
			esc = "\\n"
		case '\r':
			esc = "\\r"
		case '\t':
			esc = "\\t"
		default:
			continue
		}
		buf = append(buf, value[start:i]...)
		buf = append(buf, esc...)
		start = i + 1
	}
	return append(buf, value[start:]...)
}

func parseHexOffsets(value string) []uint32 {
	var offsets []uint32
	for _, token := range strings.Split(value, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		v, err := strconv.ParseUint(token, 16, 32)
		if err != nil {
			continue
		}
		offsets = append(offsets, uint32(v))
	}
	return offsets
}

func parseProjectText(content string) (*TextProject, error) {
	lines := splitLines(content)
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != projectMagic {
		return nil, fmt.Errorf("not a BGI_Hazuki text project")
	}

	project := &TextProject{
		DecodeCodepage: defaultCodepage,
		EncodeCodepage: defaultCodepage,
	}
	var current *TextEntry
	pushEntry := func() {
		if current != nil {
			project.Entries = append(project.Entries, *current)
			current = nil
		}
	}

	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			pushEntry()
			continue
		}
		if line[0] == '#' {
			sep := strings.IndexByte(line, '=')
			if sep == -1 {
				continue
			}
			key := strings.TrimSpace(line[1:sep])
			value := strings.TrimSpace(line[sep+1:])
			switch key {
			case "container":
				project.ContainerKind = parseContainer(value)
			case "decode_cp":
				if v, err := strconv.ParseUint(value, 10, 32); err == nil {
					project.DecodeCodepage = uint32(v)
				}
			case "encode_cp":
				if v, err := strconv.ParseUint(value, 10, 32); err == nil {
					project.EncodeCodepage = uint32(v)
				}
			}
			continue
		}
		if line == "[ENTRY]" {
			pushEntry()
			current = &TextEntry{}
			continue
		}
		if current == nil {
			continue
		}
		sep := strings.IndexByte(line, '=')
		if sep == -1 {
			continue
		}
		key := strings.TrimSpace(line[:sep])
		value := line[sep+1:]
		switch key {
		case "id":
			if v, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32); err == nil {
				current.Index = uint32(v)
			}
		case "kind":
			current.Kind = parseTextKind(strings.TrimSpace(value))
		case "text_offset":
			if v, err := strconv.ParseUint(strings.TrimSpace(value), 16, 32); err == nil {
				current.TextOffset = uint32(v)
			}
		case "code_offsets":
			current.CodeOffsets = parseHexOffsets(value)
		case "comment":
			current.Comment = UnescapeProjectText(value)
		case "src":
			current.OriginalText = UnescapeProjectText(value)
		case "dst":
			current.TranslationText = UnescapeProjectText(value)
		}
	}
	pushEntry()
	return project, nil
}

func splitLines(value string) []string {
	var lines []string
	var current strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\r' {
			continue
		}
		if value[i] == '\n' {
			lines = append(lines, current.String())
			current.Reset()
			continue
		}
		current.WriteByte(value[i])
	}
	lines = append(lines, current.String())
	return lines
}
