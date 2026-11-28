package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// The Grid logo (assets/logo.svg), drawn in code so the binary needs no image files.
var gridDots = [][3]float64{{18, 24, 4.5}, {30, 24, 4.5}, {18, 36, 4.5}, {30, 36, 4.5}, {42, 36, 4.5}, {18, 48, 4.5}, {30, 48, 4.5}, {42, 48, 4.5}}

var hopDot = [3]float64{50, 14, 6}

// renderIcon draws the logo at px×px. template=true gives the black-on-transparent macOS menu bar icon
// (cropped like assets/tray.svg); false gives the blue app tile, readable on any Linux panel.
func renderIcon(px int, template bool) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, px, px))
	x0, size := 0.0, 64.0
	if template {
		x0, size = 8, 48
	}
	scale := float64(px) / size
	blue := color.NRGBA{0x25, 0x63, 0xEB, 255}
	white := color.NRGBA{255, 255, 255, 255}
	yellow := color.NRGBA{0xFD, 0xE0, 0x47, 255}
	black := color.NRGBA{0, 0, 0, 255}

	for py := 0; py < px; py++ {
		for pxl := 0; pxl < px; pxl++ {
			x, y := (float64(pxl)+0.5)/scale+x0, (float64(py)+0.5)/scale+x0
			var c color.NRGBA
			if !template {
				c = blend(c, blue, cover(roundRectDist(x, y, 64, 15), scale))
			}
			dotColor, hopColor := white, yellow
			if template {
				dotColor, hopColor = black, black
			}
			for _, d := range gridDots {
				c = blend(c, dotColor, cover(math.Hypot(x-d[0], y-d[1])-d[2], scale))
			}
			c = blend(c, hopColor, cover(math.Hypot(x-hopDot[0], y-hopDot[1])-hopDot[2], scale))
			img.SetNRGBA(pxl, py, c)
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

// cover turns a signed distance (in logo units) into pixel coverage, giving one pixel of anti-aliasing.
func cover(dist, scale float64) float64 { return math.Max(0, math.Min(1, 0.5-dist*scale)) }

func roundRectDist(x, y, size, r float64) float64 {
	h := size / 2
	qx, qy := math.Abs(x-h)-(h-r), math.Abs(y-h)-(h-r)
	return math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - r
}

// blend paints src with coverage a over dst (straight alpha).
func blend(dst, src color.NRGBA, a float64) color.NRGBA {
	if a <= 0 {
		return dst
	}
	da := float64(dst.A) / 255
	oa := a + da*(1-a)
	mix := func(s, d uint8) uint8 { return uint8((float64(s)*a + float64(d)*da*(1-a)) / oa) }
	return color.NRGBA{mix(src.R, dst.R), mix(src.G, dst.G), mix(src.B, dst.B), uint8(oa * 255)}
}

// writeIconset writes the app icon at the sizes macOS's iconutil expects.
func writeIconset(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, sz := range []int{16, 32, 128, 256, 512} {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon_%dx%d.png", sz, sz)), renderIcon(sz, false), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon_%dx%d@2x.png", sz, sz)), renderIcon(sz*2, false), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// inAppBundle reports whether this binary runs from inside Cronhop.app.
func inAppBundle() bool {
	exe, err := os.Executable()
	return err == nil && strings.Contains(exe, ".app/Contents/MacOS/")
}
