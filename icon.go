package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
)

// renderIcon draws the app icon (a white download arrow on a red square) so
// the dashboard has a favicon and a home-screen icon without any image files.
func renderIcon(size int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	const ss = 4 // supersampling for smooth edges
	top := [3]float64{0xf0, 0x45, 0x3c}
	bottom := [3]float64{0xc0, 0x15, 0x1b}
	for py := 0; py < size; py++ {
		t := float64(py) / float64(size-1)
		var bg [3]float64
		for i := range bg {
			bg[i] = top[i] + (bottom[i]-top[i])*t
		}
		for px := 0; px < size; px++ {
			hits := 0
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := (float64(px) + (float64(sx)+0.5)/ss) / float64(size)
					y := (float64(py) + (float64(sy)+0.5)/ss) / float64(size)
					if inArrow(x, y) {
						hits++
					}
				}
			}
			a := float64(hits) / (ss * ss)
			mix := func(c float64) uint8 { return uint8(c*(1-a) + 255*a + 0.5) }
			img.SetNRGBA(px, py, color.NRGBA{mix(bg[0]), mix(bg[1]), mix(bg[2]), 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// inArrow reports whether the unit-square point (x, y) is on the glyph:
// a shaft, an arrow head and a tray underneath.
func inArrow(x, y float64) bool {
	if x >= 0.44 && x <= 0.56 && y >= 0.18 && y <= 0.50 {
		return true
	}
	if x >= 0.24 && x <= 0.76 && y >= 0.77 && y <= 0.84 {
		return true
	}
	// Triangle (0.27,0.45) (0.73,0.45) (0.50,0.70).
	edge := func(ax, ay, bx, by float64) float64 { return (bx-ax)*(y-ay) - (by-ay)*(x-ax) }
	d1 := edge(0.27, 0.45, 0.73, 0.45)
	d2 := edge(0.73, 0.45, 0.50, 0.70)
	d3 := edge(0.50, 0.70, 0.27, 0.45)
	neg := d1 < 0 || d2 < 0 || d3 < 0
	pos := d1 > 0 || d2 > 0 || d3 > 0
	return !(neg && pos)
}
