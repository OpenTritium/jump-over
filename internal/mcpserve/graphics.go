package mcpserve

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	kittyStart = "\x1b_G"
	itermStart = "\x1b]1337;File="
	sixelStart = "\x1bP"
	stringEnd  = "\x1b\\"

	maxImageBytes  = 4 << 20
	maxFrameBytes  = 6 << 20
	maxImagePixels = 8 << 20
	maxImages      = 8
)

// Only inline data is meaningful on the MCP host. In particular, Kitty's
// file, temporary file and shared memory modes must never cause local I/O.
func terminalImage(s string) (int, *mcp.ImageContent) {
	s = s[:min(len(s), maxFrameBytes)]
	switch {
	case strings.HasPrefix(s, kittyStart):
		return kittyImage(s)
	case strings.HasPrefix(s, itermStart):
		fields := s[len(itermStart):]
		colon := strings.IndexAny(fields, ":\x1b\a")
		if colon < 0 || fields[colon] != ':' || !strings.Contains(";"+fields[:colon]+";", ";inline=1;") {
			return 0, nil
		}
		data := fields[colon+1:]
		end := strings.IndexAny(data, "\x1b\a")
		if end < 0 {
			return 0, nil
		}
		used := len(s) - len(data) + end + 1
		if data[end] == '\x1b' {
			if !strings.HasPrefix(data[end:], stringEnd) {
				return 0, nil
			}
			used++
		}
		raw, err := base64.StdEncoding.DecodeString(data[:end])
		if err != nil {
			return used, nil
		}
		return used, rasterImage(raw, false)
	case strings.HasPrefix(s, sixelStart):
		i := len(sixelStart)
		for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ';') {
			i++
		}
		if i == len(s) || s[i] != 'q' {
			return 0, nil
		}
		data, rest, ok := cutGraphicsString(s[i+1:])
		if !ok {
			return 0, nil
		}
		return len(s) - len(rest), encodePNG(decodeSixel(data))
	default:
		return 0, nil
	}
}

// An unexpected escape cancels a malformed sequence. Stop there instead of
// repeatedly searching the entire remaining output for a terminator.
func cutGraphicsString(s string) (string, string, bool) {
	data, tail, _ := strings.Cut(s, "\x1b")
	rest, ok := strings.CutPrefix(tail, "\\")
	return data, rest, ok
}

func kittyImage(s string) (int, *mcp.ImageContent) {
	var chunks strings.Builder
	var params map[string]string
	remaining := s
	for {
		chunk, rest, ok := cutGraphicsString(remaining[len(kittyStart):])
		if !ok {
			return len(s) - len(remaining), nil
		}
		header, body, ok := strings.Cut(chunk, ";")
		if !ok || len(header) > 1024 {
			return len(s) - len(rest), nil
		}
		first := params == nil
		if first {
			params = make(map[string]string)
		}
		more := false
		for field := range strings.SplitSeq(header, ",") {
			key, value, _ := strings.Cut(field, "=")
			if key == "m" {
				more = value == "1"
			} else if first {
				params[key] = value
			}
		}
		if !more {
			if !first {
				chunks.WriteString(body)
				body = chunks.String()
			}
			return len(s) - len(rest), kittyPayload(params, body)
		}
		if !strings.HasPrefix(rest, kittyStart) {
			return len(s) - len(rest), nil
		}
		chunks.WriteString(body)
		remaining = rest
	}
}

func kittyPayload(params map[string]string, payload string) *mcp.ImageContent {
	if action := params["a"]; action != "" && action != "T" && action != "t" {
		return nil
	}
	if medium := params["t"]; medium != "" && medium != "d" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) > maxImageBytes {
		return nil
	}
	if compression := params["o"]; compression != "" {
		if compression != "z" {
			return nil
		}
		r, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		defer r.Close()
		data, err = io.ReadAll(io.LimitReader(r, maxImageBytes+1))
		if err != nil || len(data) > maxImageBytes {
			return nil
		}
	}
	channels := 4
	switch params["f"] {
	case "100":
		return rasterImage(data, true)
	case "24":
		channels = 3
	case "32", "":
	default:
		return nil
	}
	width, _ := strconv.Atoi(params["s"])
	height, _ := strconv.Atoi(params["v"])
	if !validImageSize(width, height) || len(data) != width*height*channels {
		return nil
	}
	if channels == 3 {
		rgba := make([]byte, width*height*4)
		for i := range width * height {
			copy(rgba[4*i:], data[3*i:3*i+3])
			rgba[4*i+3] = 255
		}
		data = rgba
	}
	return encodePNG(&image.NRGBA{Pix: data, Stride: width * 4, Rect: image.Rect(0, 0, width, height)})
}

func validImageSize(width, height int) bool {
	return width > 0 && height > 0 && width <= 8192 && height <= 8192 && width*height <= maxImagePixels
}

func rasterImage(data []byte, pngOnly bool) *mcp.ImageContent {
	if len(data) > maxImageBytes {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageSize(cfg.Width, cfg.Height) || (pngOnly && format != "png") {
		return nil
	}
	switch format {
	case "png", "jpeg", "gif":
		if _, _, err := image.Decode(bytes.NewReader(data)); err == nil {
			return &mcp.ImageContent{Data: data, MIMEType: "image/" + format}
		}
	}
	return nil
}

func encodePNG(img image.Image) *mcp.ImageContent {
	if img == nil {
		return nil
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil || buf.Len() > maxImageBytes {
		return nil
	}
	return &mcp.ImageContent{Data: buf.Bytes(), MIMEType: "image/png"}
}
