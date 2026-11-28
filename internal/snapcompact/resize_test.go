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
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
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

func TestResizeImageFormatsAndScaling(t *testing.T) {
	t.Parallel()

	// 1. Landscape PNG downscale 800x400 with maxDim=400 -> 400x200.
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, makeTestImage(800, 400)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	resPNG, err := ResizeImage(pngBuf.Bytes(), 400)
	if err != nil {
		t.Fatalf("ResizeImage(png) error: %v", err)
	}
	if resPNG.MIMEType != "image/png" || !resPNG.Resized || resPNG.Width != 400 || resPNG.Height != 200 {
		t.Fatalf("PNG result = %+v, want 400x200 image/png resized=true", resPNG)
	}
	if resPNG.OriginalWidth != 800 || resPNG.OriginalHeight != 400 || resPNG.OriginalFormat != "png" {
		t.Fatalf("PNG original metadata = %+v", resPNG)
	}
	if decoded, err := png.Decode(bytes.NewReader(resPNG.Data)); err != nil || decoded.Bounds().Dx() != 400 || decoded.Bounds().Dy() != 200 {
		t.Fatalf("decoded resized PNG mismatch: err=%v", err)
	}

	// 1b. Default maxDim=0 uses DefaultMaxImageDim (1536): 1600x400 -> 1536x384.
	var wideBuf bytes.Buffer
	if err := png.Encode(&wideBuf, makeTestImage(1600, 400)); err != nil {
		t.Fatalf("encode wide png: %v", err)
	}
	resDefault, err := ResizeImage(wideBuf.Bytes(), 0)
	if err != nil {
		t.Fatalf("ResizeImage(default maxDim) error: %v", err)
	}
	if !resDefault.Resized || resDefault.Width != DefaultMaxImageDim || resDefault.Height != 384 {
		t.Fatalf("default maxDim result = %+v, want 1536x384 resized=true", resDefault)
	}

	// 2. Portrait JPEG downscale 400x800 with maxDim=400 -> 200x400.
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, makeTestImage(400, 800), &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	resJPG, err := ResizeImage(jpgBuf.Bytes(), 400)
	if err != nil {
		t.Fatalf("ResizeImage(jpeg) error: %v", err)
	}
	if resJPG.MIMEType != "image/jpeg" || !resJPG.Resized || resJPG.Width != 200 || resJPG.Height != 400 {
		t.Fatalf("JPEG result = %+v, want 200x400 image/jpeg resized=true", resJPG)
	}
	if decoded, err := jpeg.Decode(bytes.NewReader(resJPG.Data)); err != nil || decoded.Bounds().Dx() != 200 || decoded.Bounds().Dy() != 400 {
		t.Fatalf("decoded resized JPEG mismatch: err=%v", err)
	}

	// 3. Small PNG below default maxDim (1536) is not resized.
	var smallBuf bytes.Buffer
	if err := png.Encode(&smallBuf, makeTestImage(320, 200)); err != nil {
		t.Fatalf("encode small png: %v", err)
	}
	resSmall, err := ResizeImage(smallBuf.Bytes(), 0)
	if err != nil {
		t.Fatalf("ResizeImage(small) error: %v", err)
	}
	if resSmall.Resized || resSmall.Width != 320 || resSmall.Height != 200 || resSmall.MIMEType != "image/png" {
		t.Fatalf("small PNG result = %+v", resSmall)
	}

	// 4. GIF converts to PNG output.
	var gifBuf bytes.Buffer
	if err := gif.Encode(&gifBuf, makeTestImage(200, 100), nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	resGIF, err := ResizeImage(gifBuf.Bytes(), 1536)
	if err != nil {
		t.Fatalf("ResizeImage(gif) error: %v", err)
	}
	if resGIF.MIMEType != "image/png" || resGIF.OriginalFormat != "gif" || resGIF.Width != 200 || resGIF.Height != 100 {
		t.Fatalf("GIF result = %+v, want image/png from gif", resGIF)
	}
	if _, err := png.Decode(bytes.NewReader(resGIF.Data)); err != nil {
		t.Fatalf("GIF->PNG output failed decode: %v", err)
	}

	// 5. WebP decodes cleanly via golang.org/x/image/webp and outputs PNG.
	resWebP, err := ResizeImage(minimalValidWebP, 1536)
	if err != nil {
		t.Fatalf("ResizeImage(webp) error: %v", err)
	}
	if resWebP.MIMEType != "image/png" || resWebP.OriginalFormat != "webp" || resWebP.Width != 1 || resWebP.Height != 1 {
		t.Fatalf("WebP result = %+v, want 1x1 image/png from webp", resWebP)
	}
	if _, err := png.Decode(bytes.NewReader(resWebP.Data)); err != nil {
		t.Fatalf("WebP->PNG output failed decode: %v", err)
	}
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
