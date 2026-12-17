package artwork

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
)

const (
	blurSampleSize = 180
	blurRadius     = 5
	blurPasses     = 3
)

// padNonSquareWithBlur pads a non-square image onto a 1:1 square canvas, keeping the
// original image centered at full resolution and filling the empty margins with a
// Gaussian-like blurred version of the image. Square (or near-square) images and
// undecodable streams are returned untouched.
func padNonSquareWithBlur(rc io.ReadCloser) io.ReadCloser {
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || len(data) == 0 {
		return io.NopCloser(bytes.NewReader(data))
	}

	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return io.NopCloser(bytes.NewReader(data))
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return io.NopCloser(bytes.NewReader(data))
	}

	diff := w - h
	if diff < 0 {
		diff = -diff
	}
	size := max(w, h)
	// Already square (within 2% tolerance): return original bytes without re-encoding.
	if diff*50 <= size {
		return io.NopCloser(bytes.NewReader(data))
	}

	small := downsampleToSquare(img, blurSampleSize)
	boxBlurRGBA(small, blurRadius, blurPasses)

	dst := upscaleSquareBilinear(small, size)
	offsetX := (size - w) / 2
	offsetY := (size - h) / 2
	draw.Draw(dst, image.Rect(offsetX, offsetY, offsetX+w, offsetY+h), img, bounds.Min, draw.Over)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 92}); err != nil {
		return io.NopCloser(bytes.NewReader(data))
	}
	return io.NopCloser(bytes.NewReader(buf.Bytes()))
}

func downsampleToSquare(src image.Image, dim int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dim, dim))
	for y := range dim {
		sy := b.Min.Y + (y*h)/dim
		rowOff := y * dst.Stride
		for x := range dim {
			sx := b.Min.X + (x*w)/dim
			c := color.RGBAModel.Convert(src.At(sx, sy)).(color.RGBA)
			off := rowOff + x*4
			dst.Pix[off] = c.R
			dst.Pix[off+1] = c.G
			dst.Pix[off+2] = c.B
			dst.Pix[off+3] = 255
		}
	}
	return dst
}

func boxBlurRGBA(img *image.RGBA, radius, passes int) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	tmp := make([]uint8, len(img.Pix))
	stride := img.Stride
	kernel := 2*radius + 1

	for range passes {
		for y := range h {
			row := y * stride
			sumR := int(img.Pix[row]) * (radius + 1)
			sumG := int(img.Pix[row+1]) * (radius + 1)
			sumB := int(img.Pix[row+2]) * (radius + 1)
			for k := 1; k <= radius; k++ {
				off := row + min(k, w-1)*4
				sumR += int(img.Pix[off])
				sumG += int(img.Pix[off+1])
				sumB += int(img.Pix[off+2])
			}
			for x := range w {
				dstOff := row + x*4
				tmp[dstOff] = clampByte(sumR / kernel)
				tmp[dstOff+1] = clampByte(sumG / kernel)
				tmp[dstOff+2] = clampByte(sumB / kernel)
				tmp[dstOff+3] = 255

				addOff := row + min(x+radius+1, w-1)*4
				subOff := row + max(x-radius, 0)*4
				sumR += int(img.Pix[addOff]) - int(img.Pix[subOff])
				sumG += int(img.Pix[addOff+1]) - int(img.Pix[subOff+1])
				sumB += int(img.Pix[addOff+2]) - int(img.Pix[subOff+2])
			}
		}

		for x := range w {
			col := x * 4
			sumR := int(tmp[col]) * (radius + 1)
			sumG := int(tmp[col+1]) * (radius + 1)
			sumB := int(tmp[col+2]) * (radius + 1)
			for k := 1; k <= radius; k++ {
				off := min(k, h-1)*stride + col
				sumR += int(tmp[off])
				sumG += int(tmp[off+1])
				sumB += int(tmp[off+2])
			}
			for y := range h {
				dstOff := y*stride + col
				img.Pix[dstOff] = clampByte(sumR / kernel)
				img.Pix[dstOff+1] = clampByte(sumG / kernel)
				img.Pix[dstOff+2] = clampByte(sumB / kernel)
				img.Pix[dstOff+3] = 255

				addOff := min(y+radius+1, h-1)*stride + col
				subOff := max(y-radius, 0)*stride + col
				sumR += int(tmp[addOff]) - int(tmp[subOff])
				sumG += int(tmp[addOff+1]) - int(tmp[subOff+1])
				sumB += int(tmp[addOff+2]) - int(tmp[subOff+2])
			}
		}
	}
}

func upscaleSquareBilinear(src *image.RGBA, size int) *image.RGBA {
	srcDim := src.Bounds().Dx()
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	scale := float64(srcDim-1) / float64(max(size-1, 1))

	x0s := make([]int, size)
	x1s := make([]int, size)
	fxs := make([]int, size)
	for x := range size {
		sx := float64(x) * scale
		x0 := min(int(sx), srcDim-1)
		x0s[x] = x0 * 4
		x1s[x] = min(x0+1, srcDim-1) * 4
		fxs[x] = int((sx - float64(x0)) * 256)
	}

	for y := range size {
		sy := float64(y) * scale
		y0 := min(int(sy), srcDim-1)
		y1 := min(y0+1, srcDim-1)
		fy := int((sy - float64(y0)) * 256)
		invFy := 256 - fy

		row0 := y0 * src.Stride
		row1 := y1 * src.Stride
		dstRow := y * dst.Stride

		for x := range size {
			fx := fxs[x]
			invFx := 256 - fx
			w00 := invFx * invFy
			w10 := fx * invFy
			w01 := invFx * fy
			w11 := fx * fy

			p00 := row0 + x0s[x]
			p10 := row0 + x1s[x]
			p01 := row1 + x0s[x]
			p11 := row1 + x1s[x]

			dstOff := dstRow + x*4
			dst.Pix[dstOff] = clampByte((w00*int(src.Pix[p00]) + w10*int(src.Pix[p10]) + w01*int(src.Pix[p01]) + w11*int(src.Pix[p11])) >> 16)
			dst.Pix[dstOff+1] = clampByte((w00*int(src.Pix[p00+1]) + w10*int(src.Pix[p10+1]) + w01*int(src.Pix[p01+1]) + w11*int(src.Pix[p11+1])) >> 16)
			dst.Pix[dstOff+2] = clampByte((w00*int(src.Pix[p00+2]) + w10*int(src.Pix[p10+2]) + w01*int(src.Pix[p01+2]) + w11*int(src.Pix[p11+2])) >> 16)
			dst.Pix[dstOff+3] = 255
		}
	}
	return dst
}

func clampByte(v int) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v) // #nosec G115
}
