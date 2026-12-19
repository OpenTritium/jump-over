package cli

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/ansi/sixel"
	"golang.org/x/term"
)

// Don't probe the terminal. A delayed capability reply could be read as the
// answer to the challenge. Multiplexers may also filter graphics sequences.
func captchaProtocol() string {
	termName := strings.ToLower(os.Getenv("TERM"))
	program := strings.ToLower(os.Getenv("TERM_PROGRAM"))
	switch {
	case termName == "dumb":
		return "none"
	case os.Getenv("TMUX") != "" || os.Getenv("STY") != "" || strings.HasPrefix(termName, "screen") || strings.HasPrefix(termName, "tmux"):
		return "text"
	case termName == "xterm-kitty" || termName == "xterm-ghostty" || program == "kitty" || program == "ghostty" || os.Getenv("KITTY_WINDOW_ID") != "":
		return "kitty"
	case program == "iterm.app" || program == "wezterm" || os.Getenv("ITERM_SESSION_ID") != "":
		return "iterm2"
	case strings.Contains(termName, "sixel") || termName == "mlterm" || termName == "foot" || termName == "foot-extra":
		return "sixel"
	default:
		return "text"
	}
}

// The image and prompt go to the same controlling terminal, never stdout.
// Keep the path prompt available if the image cannot be displayed.
func displayCaptcha(tty *os.File, path, protocol string) bool {
	if protocol == "auto" {
		protocol = captchaProtocol()
	}
	if protocol == "none" || path == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	const maxBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 2048 || cfg.Height > 1024 {
		return false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return false
	}
	var out bytes.Buffer
	switch protocol {
	case "kitty", "iterm2":
		if format != "png" && protocol == "kitty" {
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				return false
			}
			data = buf.Bytes()
		}
		payload := base64.StdEncoding.EncodeToString(data)
		if protocol == "iterm2" {
			fmt.Fprintf(&out, "\x1b]1337;File=inline=1;size=%d:%s\a", len(data), payload)
		} else {
			// Kitty limits each chunk to 4096 base64 characters. q=2
			// suppresses terminal replies while the prompt is active.
			header := "a=T,f=100,q=2,"
			for len(payload) > 4096 {
				fmt.Fprintf(&out, "\x1b_G%sm=1;%s\x1b\\", header, payload[:4096])
				header, payload = "q=2,", payload[4096:]
			}
			fmt.Fprintf(&out, "\x1b_G%sm=0;%s\x1b\\", header, payload)
		}
	case "sixel":
		out.WriteString("\x1bPq")
		if err := new(sixel.Encoder).Encode(&out, img); err != nil {
			return false
		}
		out.WriteString("\x1b\\")
	case "text":
		width, _, _ := term.GetSize(int(tty.Fd()))
		if width < 2 {
			width = 80
		}
		drawCaptchaText(&out, img, width-1)
	default:
		return false
	}
	out.WriteByte('\n')
	_, err = out.WriteTo(tty)
	return err == nil
}

// Half blocks preserve the image aspect ratio in ordinary terminal cells.
func drawCaptchaText(out *bytes.Buffer, img image.Image, columns int) {
	bounds := img.Bounds()
	width := min(bounds.Dx(), columns)
	height := max(1, bounds.Dy()*width/bounds.Dx())
	blocks := [...]rune{' ', '▀', '▄', '█'}
	for y := 0; y < height; y += 2 {
		if y > 0 {
			out.WriteByte('\n')
		}
		for x := range width {
			mask := 0
			for row := range min(2, height-y) {
				pixel := img.At(bounds.Min.X+x*bounds.Dx()/width, bounds.Min.Y+(y+row)*bounds.Dy()/height)
				gray := color.GrayModel.Convert(pixel).(color.Gray)
				_, _, _, alpha := pixel.RGBA()
				if uint32(gray.Y)+255-(alpha>>8) < 160 {
					mask |= 1 << row
				}
			}
			out.WriteRune(blocks[mask])
		}
	}
}
