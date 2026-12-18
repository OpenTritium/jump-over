package engine

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

var framePrefix = []byte("\x1eJOV1:")

// The delimiter and random operation token separate shell output from control
// records without depending on a prompt or on pauses in command output.
type framer struct {
	pending []byte
	text    func([]byte)
	control func(string, string, []byte) bool
}

func (f *framer) feed(data []byte) {
	f.pending = append(f.pending, data...)
	for len(f.pending) > 0 {
		start := bytes.Index(f.pending, framePrefix)
		if start < 0 {
			keep := 0
			for size := min(len(f.pending), len(framePrefix)-1); size > 0; size-- {
				if bytes.Equal(f.pending[len(f.pending)-size:], framePrefix[:size]) {
					keep = size
					break
				}
			}
			cut := len(f.pending) - keep
			for pos := max(0, cut-utf8.UTFMax+1); pos < cut; pos++ {
				if utf8.RuneStart(f.pending[pos]) && !utf8.FullRune(f.pending[pos:cut]) {
					cut = pos
					break
				}
			}
			if cut == 0 {
				return
			}
			f.text(f.pending[:cut])
			f.pending = f.pending[cut:]
			return
		}
		if start > 0 {
			f.text(f.pending[:start])
			f.pending = f.pending[start:]
		}
		end := bytes.IndexByte(f.pending, '\x1f')
		if end < 0 {
			if len(f.pending) > 64<<10 {
				f.text(f.pending[:len(framePrefix)])
				f.pending = f.pending[len(framePrefix):]
				continue
			}
			return
		}
		record := f.pending[len(framePrefix):end]
		parts := bytes.SplitN(record, []byte(":"), 3)
		if len(parts) >= 2 {
			var payload []byte
			if len(parts) == 3 {
				payload = parts[2]
			}
			if !f.control(string(parts[0]), string(parts[1]), payload) {
				f.text(f.pending[:end+1])
			}
		} else {
			f.text(f.pending[:end+1])
		}
		f.pending = f.pending[end+1:]
	}
}

func (f *framer) flush() {
	if len(f.pending) != 0 {
		f.text(f.pending)
		f.pending = nil
	}
}

func shellScript(command, token string) string {
	quoted := "'" + strings.ReplaceAll(command, "'", "'\"'\"'") + "'"
	return fmt.Sprintf("__jo_done=; __jo_report() { __jo_done=1; trap - INT; printf '\\036JOV1:%s:END:%%s\\000%%s\\000%%s\\000%%s\\037' \"$1\" \"$(id -un)\" \"$(id -u)\" \"$(pwd -P)\"; }; trap '__jo_report 130' INT; printf '\\036JOV1:%s:BEGIN\\037'; eval %s; __jo_status=$?; if [ -z \"$__jo_done\" ]; then __jo_report \"$__jo_status\"; fi; unset -f __jo_report; unset __jo_done __jo_status\n", token, token, quoted)
}

func parseCompletion(payload []byte) (int, string, string, string, bool) {
	parts := bytes.SplitN(payload, []byte{0}, 4)
	if len(parts) != 4 {
		return 0, "", "", "", false
	}
	exit, err := strconv.Atoi(string(parts[0]))
	if err != nil || exit < 0 || exit > 255 {
		return 0, "", "", "", false
	}
	if len(parts[1]) == 0 || len(parts[2]) == 0 || len(parts[3]) == 0 {
		return 0, "", "", "", false
	}
	return exit, string(parts[1]), string(parts[2]), string(parts[3]), true
}

const previewPart = 8 << 10

type outputPreview struct {
	head, tail []byte
	total      int64
}

func (p *outputPreview) append(data []byte) {
	p.total += int64(len(data))
	if len(p.head) < previewPart {
		count := min(previewPart-len(p.head), len(data))
		p.head = append(p.head, data[:count]...)
		data = data[count:]
	}
	if len(data) == 0 {
		return
	}
	if len(data) >= previewPart {
		p.tail = append(p.tail[:0], data[len(data)-previewPart:]...)
		return
	}
	if overflow := len(p.tail) + len(data) - previewPart; overflow > 0 {
		copy(p.tail, p.tail[overflow:])
		p.tail = p.tail[:len(p.tail)-overflow]
	}
	p.tail = append(p.tail, data...)
}

func (p *outputPreview) snapshot() (string, bool) {
	truncated := p.total > 2*previewPart
	var output strings.Builder
	output.Grow(len(p.head) + len(p.tail) + 80)
	output.Write(p.head)
	if truncated {
		fmt.Fprintf(&output, "\n[preview truncated; read session events for retained output; %d total bytes]\n", p.total)
	}
	output.Write(p.tail)
	return strings.ToValidUTF8(output.String(), "�"), truncated
}
