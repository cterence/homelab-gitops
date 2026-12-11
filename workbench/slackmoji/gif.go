package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/gif"

	"golang.org/x/image/draw"
)

// compositeFrames renders every gif frame onto a full-canvas image,
// honoring disposal methods, so each output frame stands alone.
func compositeFrames(ctx context.Context, g *gif.GIF) ([]*image.NRGBA, error) {
	canvas := image.NewNRGBA(image.Rect(0, 0, g.Config.Width, g.Config.Height))
	frames := make([]*image.NRGBA, len(g.Image))

	var (
		saved    *image.NRGBA
		prevRect image.Rectangle
	)

	for i, fr := range g.Image {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("compositing: %w", err)
		}

		if i > 0 {
			switch g.Disposal[i-1] {
			case gif.DisposalBackground:
				clearRect(canvas, prevRect)
			case gif.DisposalPrevious:
				if saved != nil {
					canvas = saved
					saved = nil
				}
			}
		}

		if g.Disposal[i] == gif.DisposalPrevious {
			saved = cloneNRGBA(canvas)
		}

		// GIF frames replace their rect, but palette-transparent pixels
		// leave the underlying pixel untouched (that is how the delta
		// encoding round-trips), which is draw.Over for paletted sources.
		draw.Draw(canvas, fr.Rect, fr, fr.Rect.Min, draw.Over)
		prevRect = fr.Rect

		frames[i] = cloneNRGBA(canvas)
	}

	return frames, nil
}

func clearRect(img *image.NRGBA, r image.Rectangle) {
	r = r.Intersect(img.Bounds())

	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			img.SetNRGBA(x, y, color.NRGBA{})
		}
	}
}

func cloneNRGBA(img *image.NRGBA) *image.NRGBA {
	out := image.NewNRGBA(img.Bounds())
	draw.Draw(out, img.Bounds(), img, img.Bounds().Min, draw.Src)

	return out
}

func encodeGIF(frames []*image.Paletted, disposal []byte, delays []int, loopCount int) ([]byte, error) {
	g := &gif.GIF{
		Image:     frames,
		Delay:     delays,
		Disposal:  disposal,
		LoopCount: loopCount,
		Config: image.Config{
			ColorModel: frames[0].Palette,
			Width:      frames[0].Bounds().Dx(),
			Height:     frames[0].Bounds().Dy(),
		},
	}

	var buf bytes.Buffer

	if err := gif.EncodeAll(&buf, g); err != nil {
		return nil, fmt.Errorf("encoding gif: %w", err)
	}

	return buf.Bytes(), nil
}

func paletteSize(g *gif.GIF) int {
	if len(g.Image) == 0 {
		return 0
	}

	return len(g.Image[0].Palette)
}

// countGIFFrames counts image descriptors by walking the block
// structure, never decoding pixels, so frame limits bind before
// DecodeAll allocates one buffer per frame. ok is false when the
// structure is not understood; the count is then not trusted.
func countGIFFrames(data []byte) (frames int, ok bool) {
	// header (6 bytes) + logical screen descriptor (7 bytes)
	if len(data) < 13 {
		return 0, false
	}

	if hdr := data[:6]; string(hdr) != "GIF87a" && string(hdr) != "GIF89a" {
		return 0, false
	}

	// packed field of the logical screen descriptor decides the GCT
	pos := 13
	if data[10]&0x80 != 0 {
		pos += 3 << ((data[10] & 0x7) + 1)
	}

	for {
		if pos >= len(data) {
			return 0, false
		}

		switch data[pos] {
		case 0x3B: // trailer
			return frames, true
		case 0x21: // extension: label, then data sub-blocks
			pos += 2

			next, ok := skipSubBlocks(data, pos)
			if !ok {
				return 0, false
			}

			pos = next
		case 0x2C: // image descriptor
			if pos+10 > len(data) {
				return 0, false
			}

			// packed field decides the local color table
			packed := data[pos+9]
			pos += 10

			if packed&0x80 != 0 {
				pos += 3 << ((packed & 0x7) + 1)
			}

			// LZW minimum code size, then data sub-blocks
			if pos >= len(data) {
				return 0, false
			}

			pos++

			next, ok := skipSubBlocks(data, pos)
			if !ok {
				return 0, false
			}

			pos = next
			frames++
		default:
			return 0, false
		}
	}
}

// skipSubBlocks skips length-prefixed sub-blocks until the zero
// terminator, returning the position after it.
func skipSubBlocks(data []byte, pos int) (int, bool) {
	for {
		if pos >= len(data) {
			return 0, false
		}

		n := int(data[pos])
		pos++

		if n == 0 {
			return pos, true
		}

		if pos+n > len(data) {
			return 0, false
		}

		pos += n
	}
}
