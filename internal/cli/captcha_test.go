package cli

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCaptchaInlineRoundTrip(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 128, 40))
	random := rand.NewChaCha8([32]byte{})
	_, _ = random.Read(img.Pix)
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "challenge.png")
	if err := os.WriteFile(path, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"TMUX", "STY", "ITERM_SESSION_ID", "KITTY_WINDOW_ID"} {
		t.Setenv(key, "")
	}
	for _, name := range []string{"kitty", "iTerm.app"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("TERM_PROGRAM", name)
			file, err := os.CreateTemp(t.TempDir(), "display")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if !displayCaptcha(file, path, "auto") {
				t.Fatal("image fell back to a file path")
			}
			out, err := os.ReadFile(file.Name())
			if err != nil {
				t.Fatal(err)
			}
			var encoded strings.Builder
			if name == "kitty" {
				chunks := strings.Split(strings.TrimSuffix(string(out), "\x1b\\\n"), "\x1b\\")
				for i, chunk := range chunks {
					header, body, ok := strings.Cut(chunk, ";")
					if !ok || !strings.HasPrefix(header, "\x1b_G") || len(body) > 4096 || strings.Contains(header, "m=1") != (i < len(chunks)-1) {
						t.Fatalf("invalid Kitty chunk %d (%q, %d bytes)", i, header, len(body))
					}
					encoded.WriteString(body)
				}
			} else {
				header, payload, _ := strings.Cut(string(out), ":")
				if !strings.HasPrefix(header, "\x1b]1337;File=inline=1") {
					t.Fatalf("expected an inline image, got %q", header)
				}
				encoded.WriteString(strings.TrimSuffix(payload, "\a\n"))
			}
			decoded, err := base64.StdEncoding.DecodeString(encoded.String())
			if err != nil || !bytes.Equal(decoded, data.Bytes()) {
				t.Fatalf("captcha payload changed (%v)", err)
			}
		})
	}
}

func TestTextCaptchaPreservesForegroundAndTransparency(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	img.Set(0, 0, color.Black)
	img.Set(1, 1, color.Black)
	img.Set(2, 1, color.White)
	var out bytes.Buffer
	drawCaptchaText(&out, img, 80)
	if out.String() != "▀▄ " {
		t.Fatalf("unexpected terminal pixels %q", out.String())
	}
}

func TestUnreadableCaptchaKeepsPathPrompt(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	path := filepath.Join(t.TempDir(), "captcha.png")
	if err := os.WriteFile(path, []byte("<html>session expired</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if displayCaptcha(file, path, "kitty") {
		t.Fatal("a server error page hid the path prompt")
	}
	if info, err := file.Stat(); err != nil || info.Size() != 0 {
		t.Fatal("invalid image was sent to the terminal")
	}
}
