package mcpserve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/OpenTritium/jump-over/internal/model"
)

// An operation preview and the corresponding watch events can contain the
// same picture. Keep references in the text and send the bytes only once.
type inlineImages struct {
	items   []*mcp.ImageContent
	size    int
	decoded int
}

func (images *inlineImages) reference(img *mcp.ImageContent) string {
	for n, previous := range images.items {
		if bytes.Equal(img.Data, previous.Data) {
			return fmt.Sprintf("[image %d]", n+1)
		}
	}
	if len(images.items) >= maxImages || images.size+len(img.Data) > maxImageBytes {
		return "[image omitted: response limit]"
	}
	images.items = append(images.items, img)
	images.size += len(img.Data)
	return fmt.Sprintf("[image %d]", len(images.items))
}

// PTY reads can divide a control sequence anywhere, including inside its
// introducer or terminator. Map each replacement back to the event in which
// it starts without moving surrounding text between event cursors.
func (images *inlineImages) extract(parts ...*string) bool {
	var source string
	if len(parts) == 1 {
		source = *parts[0]
	} else {
		var joined strings.Builder
		for _, part := range parts {
			joined.WriteString(*part)
		}
		source = joined.String()
	}
	changed := false
	start, consumed := 0, 0
	for _, part := range parts {
		end := start + len(*part)
		keep := max(start, consumed)
		var out strings.Builder
		// Bound expensive decode attempts as well as attachment bytes. A
		// watch can include both the output and its completion preview.
		for pos := keep; pos < end && images.decoded < 2*maxImages; {
			index := strings.IndexByte(source[pos:end], '\x1b')
			if index < 0 {
				break
			}
			pos += index
			used, img := terminalImage(source[pos:])
			if used > 0 {
				images.decoded++
			}
			if img == nil {
				pos += max(used, 1)
				continue
			}
			out.WriteString(source[keep:pos])
			out.WriteString(images.reference(img))
			pos += used
			keep, consumed = pos, pos
			changed = true
		}
		if keep != start {
			if keep < end {
				out.WriteString(source[keep:end])
			}
			*part = out.String()
		}
		start = end
	}
	return changed
}

// Explicit content suppresses the SDK's automatic JSON text fallback. Include
// it alongside the images so text-only hosts still get the whole result.
func withImages[T any](v T, images *inlineImages) (*mcp.CallToolResult, T, error) {
	if len(images.items) == 0 {
		return text(v)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, v, err
	}
	content := make([]mcp.Content, 1, len(images.items)+1)
	content[0] = &mcp.TextContent{Text: string(data)}
	for _, img := range images.items {
		content = append(content, img)
	}
	return &mcp.CallToolResult{Content: content}, v, nil
}

func (s *serverAdapter) operationResult(ctx context.Context, op model.Operation) (*mcp.CallToolResult, operationOut, error) {
	var images inlineImages
	s.extractOperation(ctx, &op, &images)
	return withImages(operationOut{Operation: op}, &images)
}

func (s *serverAdapter) extractOperation(ctx context.Context, op *model.Operation, images *inlineImages) {
	if !op.OutputTruncated {
		images.extract(&op.Output)
		return
	}
	// The engine keeps only the first and last 8 KiB in an operation. Never
	// decode a preview spliced through the middle of an image. Replay only
	// retained output for this operation, never the command itself.
	if images.decoded >= 2*maxImages || (!strings.Contains(op.Output, kittyStart) &&
		!strings.Contains(op.Output, itermStart) && !strings.Contains(op.Output, sixelStart) &&
		!strings.Contains(op.Output, stringEnd) && !strings.Contains(op.Output, "\a")) {
		return
	}
	var output strings.Builder
	var missing, tooLarge bool
	err := s.sessions.EventPages(ctx, op.SessionID, func(page model.EventPage) bool {
		if page.Gap {
			missing = true
		}
		for _, ev := range page.Events {
			if ev.OperationID != op.ID {
				continue
			}
			if ev.Type == "operation.started" {
				missing = false
			}
			if ev.OperationTerminal() {
				return false
			}
			if ev.Type == "operation.output" {
				if output.Len()+len(ev.Text) > maxFrameBytes {
					tooLarge = true
					return false
				}
				output.WriteString(ev.Text)
			}
		}
		return true
	})
	if err != nil || tooLarge || missing {
		return // Preserve the original preview when the retained history is incomplete.
	}
	full := output.String()
	if images.extract(&full) {
		if len(full) <= 16<<10 {
			op.Output, op.OutputTruncated = full, false
		} else {
			op.Output = strings.ToValidUTF8(full[:8<<10]+"\n[preview truncated]\n"+full[len(full)-(8<<10):], "�")
		}
	}
}

func (s *serverAdapter) watchResult(ctx context.Context, out watchOut) (*mcp.CallToolResult, watchOut, error) {
	var images inlineImages
	var parts []*string
	var operationID string
	flush := func() {
		if len(parts) > 0 {
			images.extract(parts...)
			parts = parts[:0]
		}
	}
	for i := range out.Events {
		ev := &out.Events[i]
		if ev.Operation != nil || ev.OperationID != operationID || ev.Type == "stream.gap" {
			flush()
		}
		if ev.Text != "" && (len(parts) > 0 || strings.Contains(ev.Text, "\x1b")) {
			operationID = ev.OperationID
			parts = append(parts, &ev.Text)
		}
		if ev.Operation != nil {
			s.extractOperation(ctx, ev.Operation, &images)
		}
	}
	flush()
	return withImages(out, &images)
}
