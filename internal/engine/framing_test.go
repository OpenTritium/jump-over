package engine

import (
	"strings"
	"testing"
)

func TestFramerHandlesEveryByteBoundary(t *testing.T) {
	var output strings.Builder
	var token, kind, payload string
	parser := framer{text: func(data []byte) { output.Write(data) }, control: func(value, name string, data []byte) bool {
		token = value
		kind = name
		payload = string(data)
		return true
	}}
	input := "前缀🙂\x1eJOV1:token:END:0\x00alice\x001000\x00/项目\x1f后缀"
	for index := range len(input) {
		parser.feed([]byte(input[index : index+1]))
	}
	parser.flush()
	if output.String() != "前缀🙂后缀" {
		t.Fatalf("UTF-8 or split marker lost: %q", output.String())
	}
	exit, user, uid, cwd, ok := parseCompletion([]byte(payload))
	if token != "token" || kind != "END" || !ok || exit != 0 || user != "alice" || uid != "1000" || cwd != "/项目" {
		t.Fatalf("completion record was damaged: %q %q %q", token, kind, payload)
	}
}

func TestPreviewRetainsBeginningAndEnd(t *testing.T) {
	var preview outputPreview
	preview.append([]byte("begin:" + strings.Repeat("x", previewPart*3)))
	preview.append([]byte(":end"))
	output, truncated := preview.snapshot()
	if !truncated || !strings.HasPrefix(output, "begin:") || !strings.HasSuffix(output, ":end") {
		t.Fatalf("preview lost useful output: %q", output)
	}
}

func TestUnrecognizedControlLikeOutputIsPreserved(t *testing.T) {
	var output strings.Builder
	parser := framer{text: func(data []byte) { output.Write(data) }, control: func(string, string, []byte) bool { return false }}
	literal := "ordinary\x1eJOV1:not-our-token:END:0\x1foutput"
	parser.feed([]byte(literal))
	parser.flush()
	if output.String() != literal {
		t.Fatalf("ordinary terminal bytes were swallowed: %q", output.String())
	}
}
