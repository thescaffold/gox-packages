package images

import (
	"image"
	"image/color"
)

// shrink resizes img to dw by dh, each no larger than img's own: every output
// pixel is the average of the source area it covers. It reads one row at a
// time, so it needs little memory beyond the two pictures.
func shrink(img image.Image, dw, dh int) *image.NRGBA {
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dw, dh = min(dw, sw), min(dh, sh)
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	row := make([]float32, sw*4)  // source row, premultiplied
	line := make([]float32, dw*4) // the row after horizontal averaging
	acc := make([]float32, dw*4)  // rows added up
	var weight float32
	read := rowReader(img)

	// Positions are counted in units of 1/dw (across) and 1/dh (down) of a
	// source pixel, so the arithmetic is exact: a source pixel is dw units
	// wide and an output pixel sw units.
	dy, left := 0, sh // units of the current output row still to fill
	for y := range sh {
		read(b.Min.Y+y, row)
		clear(line)
		dx, room := 0, sw
		for x := range sw {
			px := row[x*4 : x*4+4 : x*4+4]
			for units := dw; units > 0; {
				n := min(units, room)
				f := float32(n)
				d := line[dx*4 : dx*4+4 : dx*4+4]
				d[0] += px[0] * f
				d[1] += px[1] * f
				d[2] += px[2] * f
				d[3] += px[3] * f
				units -= n
				if room -= n; room == 0 {
					dx, room = dx+1, sw
				}
			}
		}
		for units := dh; units > 0; {
			n := min(units, left)
			f := float32(n)
			for i, v := range line {
				acc[i] += v * f
			}
			weight += f
			units -= n
			if left -= n; left == 0 {
				emit(dst.Pix[dy*dst.Stride:], acc, weight*float32(sw))
				clear(acc)
				dy, left, weight = dy+1, sh, 0
			}
		}
	}
	return dst
}

// emit writes one output row, taking the premultiplication back out.
func emit(pix []uint8, acc []float32, weight float32) {
	for i := 0; i < len(acc); i += 4 {
		a := acc[i+3] / weight
		if a < 0.5/257 {
			continue // transparent
		}
		s := 255 / a / weight
		pix[i], pix[i+1], pix[i+2] = clamp8(acc[i]*s), clamp8(acc[i+1]*s), clamp8(acc[i+2]*s)
		pix[i+3] = clamp8(a / 257)
	}
}

func clamp8(v float32) uint8 {
	switch v += 0.5; {
	case v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(v)
}

// rowReader returns a function that reads row y as premultiplied 16-bit values.
func rowReader(img image.Image) func(y int, out []float32) {
	b := img.Bounds()
	switch m := img.(type) {
	case *image.YCbCr:
		return func(y int, out []float32) {
			for x := b.Min.X; x < b.Max.X; x++ {
				yi, ci := m.YOffset(x, y), m.COffset(x, y)
				r, g, bl := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
				out[0], out[1], out[2], out[3] = float32(r)*257, float32(g)*257, float32(bl)*257, 65535
				out = out[4:]
			}
		}
	case image.RGBA64Image: // every picture type of the standard library
		return func(y int, out []float32) {
			for x := b.Min.X; x < b.Max.X; x++ {
				c := m.RGBA64At(x, y)
				out[0], out[1], out[2], out[3] = float32(c.R), float32(c.G), float32(c.B), float32(c.A)
				out = out[4:]
			}
		}
	}
	return func(y int, out []float32) {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, a := img.At(x, y).RGBA()
			out[0], out[1], out[2], out[3] = float32(r), float32(g), float32(bl), float32(a)
			out = out[4:]
		}
	}
}

// orientate turns a picture the way its Exif orientation (1 to 8) says.
func orientate(m *image.NRGBA, o int) *image.NRGBA {
	if o <= 1 || o > 8 {
		return m
	}
	w, h := m.Rect.Dx(), m.Rect.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := range h {
		for x := range w {
			var dx, dy int
			switch o {
			case 2: // mirrored
				dx, dy = w-1-x, y
			case 3: // upside down
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6: // needs a quarter turn clockwise
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8: // needs a quarter turn anticlockwise
				dx, dy = y, w-1-x
			}
			copy(dst.Pix[dy*dst.Stride+dx*4:][:4], m.Pix[y*m.Stride+x*4:][:4])
		}
	}
	return dst
}
