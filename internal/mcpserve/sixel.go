package mcpserve

import (
	"image"
	"image/color"

	"github.com/charmbracelet/x/ansi/sixel"
)

// Sixel permits both an explicit raster and implicit dimensions inferred from
// runs and line breaks. Bound the expanded work before allocating or drawing.
func decodeSixel(data string) image.Image {
	width, height := walkSixel(data, nil)
	if !validImageSize(width, height) {
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	walkSixel(data, img)
	return img
}

func walkSixel(data string, img *image.RGBA) (int, int) {
	var palette color.Palette
	var ink color.RGBA
	if img != nil {
		palette = sixel.DefaultPalette()
		ink = color.RGBAModel.Convert(palette[0]).(color.RGBA)
	}
	var x, y, width, height, columns int
	var rasterWidth, rasterHeight int
	for len(data) > 0 {
		ch := data[0]
		data = data[1:]
		run := 1
		switch ch {
		case '\r', '\n':
			continue
		case '$':
			x = 0
			continue
		case '-':
			x, y = 0, y+6
			continue
		case '!', '#', '"':
			var p [5]int
			n := 0
			for {
				if n == len(p) || len(data) == 0 || data[0] < '0' || data[0] > '9' {
					return 0, 0
				}
				for len(data) > 0 && data[0] >= '0' && data[0] <= '9' {
					p[n] = p[n]*10 + int(data[0]-'0')
					if p[n] > 8192 {
						return 0, 0
					}
					data = data[1:]
				}
				n++
				if len(data) == 0 || data[0] != ';' {
					break
				}
				data = data[1:]
			}
			switch ch {
			case '"':
				if n != 2 && n != 4 {
					return 0, 0
				}
				rasterWidth, rasterHeight = p[2], p[3]
				continue
			case '#':
				if p[0] > 255 || (n != 1 && n != 5) {
					return 0, 0
				}
				if n == 5 && (p[1] < 1 || p[1] > 2 || p[2] > 360 || (p[1] == 2 && p[2] > 100) || p[3] > 100 || p[4] > 100) {
					return 0, 0
				}
				if img != nil {
					if n == 5 {
						if p[1] == 1 {
							// DEC HLS starts at blue, conventional HSL at red.
							p[2] = (p[2] + 240) % 360
						}
						palette[p[0]] = sixel.Color{Pc: p[0], Pu: p[1], Px: p[2], Py: p[3], Pz: p[4]}
					}
					ink = color.RGBAModel.Convert(palette[p[0]]).(color.RGBA)
				}
				continue
			case '!':
				if n != 1 || p[0] == 0 || len(data) == 0 {
					return 0, 0
				}
				run, ch, data = p[0], data[0], data[1:]
			}
		}
		columns += run
		if ch < '?' || ch > '~' || x+run > 8192 || y >= 8192 || columns > maxImagePixels*2 {
			return 0, 0
		}
		if img != nil {
			for row := range 6 {
				if (ch-'?')&(1<<row) != 0 {
					for col := range run {
						img.SetRGBA(x+col, y+row, ink)
					}
				}
			}
		}
		x += run
		width, height = max(width, x), y+6
	}
	if columns == 0 {
		return 0, 0
	}
	if rasterHeight > 0 {
		height = rasterHeight
	}
	return max(width, rasterWidth), height
}
