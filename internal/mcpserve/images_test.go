package mcpserve

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/model"
)

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	random := rand.NewChaCha8([32]byte{})
	_, _ = random.Read(img.Pix)
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func callWithImages(t *testing.T, client *mcp.ClientSession, name string, args map[string]any, out any) []*mcp.ImageContent {
	t.Helper()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatal(resultText(result))
	}
	var images []*mcp.ImageContent
	for _, c := range result.Content {
		if img, ok := c.(*mcp.ImageContent); ok {
			images = append(images, img)
		}
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
	var plain any
	if err := json.Unmarshal([]byte(resultText(result)), &plain); err != nil {
		t.Fatalf("missing JSON text fallback: %v", err)
	}
	fallback, err := json.Marshal(plain)
	if err != nil || !bytes.Equal(fallback, data) {
		t.Fatalf("MCP text disagrees with structured result: %v", err)
	}
	return images
}

func TestMCPInlineImagesPreserveOperation(t *testing.T) {
	pngData := testPNG(t, 5, 2)
	data := base64.StdEncoding.EncodeToString(pngData)
	kitty := "\x1b_Ga=T,f=100,m=1;" + data[:16] + "\x1b\\\x1b_Gm=0;" + data[16:] + "\x1b\\"
	iterm := "\x1b]1337;File=name=eA==;inline=1:" + data + "\a"
	sixel := "\x1bP0;1q\"1;1;3;6#1;2;100;0;0!3~$#2;2;0;0;100@\x1b\\"
	var compressed bytes.Buffer
	z := zlib.NewWriter(&compressed)
	_, _ = z.Write([]byte{0, 255, 0})
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	rgb := "\x1b_Ga=T,f=24,o=z,s=1,v=1;" + base64.StdEncoding.EncodeToString(compressed.Bytes()) + "\x1b\\"
	output := "左" + kitty + "中" + iterm + "图" + sixel + rgb + "右\n"
	client, closeClient := connectTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.Operation{ID: "o1", SessionID: "s1", State: "failed", ExitCode: new(17), Output: output})
	}))
	defer closeClient()
	for _, tool := range []string{"run", "read", "wait", "cancel"} {
		t.Run(tool, func(t *testing.T) {
			args := map[string]any{"session": "s1"}
			if tool == "run" {
				args["command"] = "plot"
			} else {
				args["operation_id"] = "o1"
			}
			var out operationOut
			images := callWithImages(t, client, tool, args, &out)
			if len(images) != 3 || !bytes.Equal(images[0].Data, pngData) || images[0].MIMEType != "image/png" {
				t.Fatalf("incorrect inline images: %d, output %q", len(images), out.Operation.Output)
			}
			op := out.Operation
			if op.Output != "左[image 1]中[image 1]图[image 2][image 3]右\n" || op.ID != "o1" || op.State != "failed" || op.ExitCode == nil || *op.ExitCode != 17 {
				t.Fatalf("operation changed: %+v", op)
			}
			grid, err := png.Decode(bytes.NewReader(images[1].Data))
			if err != nil || grid.Bounds() != image.Rect(0, 0, 3, 6) || grid.At(0, 0) != (color.RGBA{B: 255, A: 255}) || grid.At(2, 5) != (color.RGBA{R: 255, A: 255}) {
				t.Fatalf("incorrect Sixel palette, run or dimensions: %v", err)
			}
			pixel, err := png.Decode(bytes.NewReader(images[2].Data))
			if err != nil || pixel.At(0, 0) != (color.RGBA{G: 255, A: 255}) {
				t.Fatalf("compressed RGB did not round-trip: %v", err)
			}
		})
	}
}

func TestWatchCombinesImageFragmentsAndStopsOnFilteredCompletion(t *testing.T) {
	data := testPNG(t, 4, 4)
	body := "\x1b]1337;File=inline=1:" + base64.StdEncoding.EncodeToString(data) + "\x1b\\"
	parts := []string{"before" + body[:1], body[1:24], body[24 : len(body)-1], body[len(body)-1:] + "after"}
	client, closeClient := connectTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		for i, part := range parts {
			_ = enc.Encode(model.Event{Sequence: uint64(i + 1), Type: "operation.output", OperationID: "o1", Text: part})
		}
		op := model.Operation{ID: "o1", State: "completed", Output: strings.Join(parts, "")}
		_ = enc.Encode(model.Event{Sequence: 5, Type: "operation.completed", OperationID: "o1", Operation: &op})
		_ = enc.Encode(model.Event{Sequence: 6, Type: "operation.output", OperationID: "other", Text: "later"})
	}))
	defer closeClient()
	for _, filter := range []string{"", "operation.output"} {
		var watch watchOut
		images := callWithImages(t, client, "watch", map[string]any{"session": "s1", "until_operation": "o1", "types": filter}, &watch)
		if len(images) != 1 || !bytes.Equal(images[0].Data, data) || watch.LastCursor != 5 || watch.TimedOut {
			t.Fatalf("watch returned %d images, cursor %d, timeout %t", len(images), watch.LastCursor, watch.TimedOut)
		}
		if len(watch.Events) < 4 || watch.Events[0].Text != "before[image 1]" || watch.Events[1].Text != "" || watch.Events[2].Text != "" || watch.Events[3].Text != "after" {
			t.Fatalf("changed event boundaries: %+v", watch.Events)
		}
		if filter == "" && (len(watch.Events) != 5 || watch.Events[4].Operation.Output != "before[image 1]after") {
			t.Fatal("completion preview not rendered")
		}
		if filter != "" && len(watch.Events) != 4 {
			t.Fatal("filtered watch consumed unrelated output")
		}
	}
}

func TestReadLatestImageBeyondFirstEventPageAndPreview(t *testing.T) {
	data := testPNG(t, 100, 100)
	body := "begin\x1b]1337;File=inline=1:" + base64.StdEncoding.EncodeToString(data) + "\aend"
	preview := body[:8192] + "\n[preview truncated]\n" + body[len(body)-8192:]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sessions/s1/events", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		page := model.EventPage{NextCursor: uint64(after)}
		for seq := after + 1; seq <= min(304, after+limit); seq++ {
			ev := model.Event{Sequence: uint64(seq), Type: "operation.output", OperationID: "older", Text: "old"}
			if seq > 300 {
				ev.OperationID = "latest"
				ev.Text = body[(seq-301)*len(body)/4 : (seq-300)*len(body)/4]
			}
			page.Events = append(page.Events, ev)
			page.NextCursor = ev.Sequence
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	mux.HandleFunc("GET /v1/sessions/s1/operations/latest", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.Operation{ID: "latest", SessionID: "s1", State: "completed", OutputTruncated: true, Output: preview})
	})
	client, closeClient := connectTestClient(t, mux)
	defer closeClient()
	var out operationOut
	images := callWithImages(t, client, "read", map[string]any{"session": "s1"}, &out)
	if len(images) != 1 || !bytes.Equal(images[0].Data, data) || out.Operation.Output != "begin[image 1]end" || out.Operation.OutputTruncated {
		t.Fatalf("failed to recover latest image: %d images, output length %d", len(images), len(out.Operation.Output))
	}
}

func TestInvalidGraphicsStayText(t *testing.T) {
	for _, input := range []string{
		"\x1b[32mordinary color\x1b[0m",
		"\x1b_Ga=T,f=100,t=f;L3RtcC9pbWc=\x1b\\",
		"\x1b_Ga=T,f=24,s=1,v=1,m=1;////\x1b\\",
		"\x1b]1337;File=inline=0:data\a",
		"\x1b]1337;File=inline=1:YmFk\a",
		"\x1bPq#999;2;0;0;0~\x1b\\",
		"\x1bPq!99999999999~\x1b\\",
		"\x1bPq\"1;1;8192;8192~\x1b\\",
		"\x1b_Gf=32,s=1,v=1;incomplete",
	} {
		var images inlineImages
		text := input
		if images.extract(&text) || text != input || len(images.items) != 0 {
			t.Fatalf("unsupported output was changed: %q", input)
		}
	}
}

func TestImageResponseLimitPreservesFollowingText(t *testing.T) {
	var images inlineImages
	var output strings.Builder
	for i := range maxImages + 1 {
		output.WriteString("\x1b_Gf=24,s=1,v=1;" + base64.StdEncoding.EncodeToString([]byte{byte(i), 0, 0}) + "\x1b\\")
	}
	output.WriteString("done")
	text := output.String()
	images.extract(&text)
	if len(images.items) != maxImages || !strings.HasSuffix(text, "[image omitted: response limit]done") {
		t.Fatalf("image limit swallowed text or included excess images: %q", text)
	}
}
