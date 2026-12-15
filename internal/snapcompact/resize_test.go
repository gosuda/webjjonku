package snapcompact

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func makeTestImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(x % 256),
				G: uint8(y % 256),
				B: 120,
				A: 255,
			})
		}
	}
	return img
}

func makeBombPNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ihdr)))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr)

	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte("IHDR"))
	_, _ = crc.Write(ihdr)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	buf.Write(crcBuf[:])
	return buf.Bytes()
}

// Valid minimal 1x1 lossless WebP (VP8L) image.
var minimalValidWebP = []byte{
	'R', 'I', 'F', 'F', 0x1a, 0x00, 0x00, 0x00,
	'W', 'E', 'B', 'P', 'V', 'P', '8', 'L',
	0x0d, 0x00, 0x00, 0x00, 0x2f, 0x00, 0x00, 0x00,
	0x00, 0x07, 0x10, 0x11, 0x11, 0x88, 0x88, 0xfe,
	0x07, 0x00,
}

func pngData(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, makeTestImage(w, h)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func jpegData(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, makeTestImage(w, h), &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func gifData(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := gif.Encode(&buf, makeTestImage(w, h), nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func resizeMust(t *testing.T, data []byte, maxDim int) *ResizedImage {
	t.Helper()
	res, err := ResizeImage(data, maxDim)
	if err != nil {
		t.Fatalf("ResizeImage error: %v", err)
	}
	return res
}

func checkBounds(t *testing.T, img image.Image, want image.Point) {
	t.Helper()
	if got := img.Bounds().Size(); got != want {
		t.Fatalf("decoded bounds = %v, want %v", got, want)
	}
}

func checkPNGDownscale(t *testing.T) {
	res := resizeMust(t, pngData(t, 800, 400), 400)
	if res.MIMEType != "image/png" || !res.Resized || res.Width != 400 || res.Height != 200 {
		t.Fatalf("PNG result = %+v, want 400x200 image/png resized=true", res)
	}
	if res.OriginalWidth != 800 || res.OriginalHeight != 400 || res.OriginalFormat != "png" {
		t.Fatalf("PNG original metadata = %+v", res)
	}
	checkBounds(t, decodePNG(t, res.Data), image.Pt(400, 200))
}

func checkPNGDefaultDim(t *testing.T) {
	res := resizeMust(t, pngData(t, 1600, 400), 0)
	if !res.Resized || res.Width != DefaultMaxImageDim || res.Height != 384 {
		t.Fatalf("default maxDim result = %+v, want 1536x384 resized=true", res)
	}
}

func checkJPEGDownscale(t *testing.T) {
	res := resizeMust(t, jpegData(t, 400, 800), 400)
	if res.MIMEType != "image/jpeg" || !res.Resized || res.Width != 200 || res.Height != 400 {
		t.Fatalf("JPEG result = %+v, want 200x400 image/jpeg resized=true", res)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatalf("decoded resized JPEG mismatch: err=%v", err)
	}
	checkBounds(t, decoded, image.Pt(200, 400))
}

func checkSmallPNG(t *testing.T) {
	res := resizeMust(t, pngData(t, 320, 200), 0)
	if res.Resized || res.Width != 320 || res.Height != 200 || res.MIMEType != "image/png" {
		t.Fatalf("small PNG result = %+v", res)
	}
}

func checkGIFToPNG(t *testing.T) {
	res := resizeMust(t, gifData(t, 200, 100), 1536)
	if res.MIMEType != "image/png" || res.OriginalFormat != "gif" || res.Width != 200 || res.Height != 100 {
		t.Fatalf("GIF result = %+v, want image/png from gif", res)
	}
	decodePNG(t, res.Data)
}

func checkWebPToPNG(t *testing.T) {
	res := resizeMust(t, minimalValidWebP, 1536)
	if res.MIMEType != "image/png" || res.OriginalFormat != "webp" || res.Width != 1 || res.Height != 1 {
		t.Fatalf("WebP result = %+v, want 1x1 image/png from webp", res)
	}
	decodePNG(t, res.Data)
}

func TestResizeImageFormatsAndScaling(t *testing.T) {
	t.Parallel()
	checkPNGDownscale(t)
	checkPNGDefaultDim(t)
	checkJPEGDownscale(t)
	checkSmallPNG(t)
	checkGIFToPNG(t)
	checkWebPToPNG(t)
}

func TestResizeImageGuardsAndDecompressionBombs(t *testing.T) {
	t.Parallel()

	if _, err := ResizeImage(nil, 1536); !errors.Is(err, ErrEmptyImageData) {
		t.Fatalf("empty data err = %v, want ErrEmptyImageData", err)
	}

	oversized := make([]byte, MaxImageInputBytes+1)
	if _, err := ResizeImage(oversized, 1536); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("oversized err = %v, want ErrImageTooLarge", err)
	}

	var smallBuf bytes.Buffer
	_ = png.Encode(&smallBuf, makeTestImage(16, 16))
	for _, badDim := range []int{-1, 1, 127, 4097, 8192} {
		if _, err := ResizeImage(smallBuf.Bytes(), badDim); !errors.Is(err, ErrInvalidMaxDim) {
			t.Errorf("maxDim=%d err = %v, want ErrInvalidMaxDim", badDim, err)
		}
	}

	// Edge bomb (> MaxDecodeDim = 16384).
	if _, err := ResizeImage(makeBombPNGHeader(20000, 100), 1536); !errors.Is(err, ErrImageBomb) {
		t.Fatalf("edge bomb err = %v, want ErrImageBomb", err)
	}

	// Pixel count bomb (10000x10000 = 100M > 64M pixels, even though each dim <= 16384).
	if _, err := ResizeImage(makeBombPNGHeader(10000, 10000), 1536); !errors.Is(err, ErrImageBomb) {
		t.Fatalf("pixel bomb err = %v, want ErrImageBomb", err)
	}
}
