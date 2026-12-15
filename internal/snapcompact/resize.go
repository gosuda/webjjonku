package snapcompact

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"math"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	// MaxImageInputBytes is the maximum input image size accepted by ResizeImage (5 MiB).
	MaxImageInputBytes = 5 * 1024 * 1024
	// DefaultMaxImageDim is the default longest-edge dimension for ResizeImage.
	DefaultMaxImageDim = 1536
	// MinImageDim is the minimum allowed maxDim for ResizeImage.
	MinImageDim = 128
	// MaxImageDim is the maximum allowed maxDim for ResizeImage.
	MaxImageDim = 4096

	// Decompression bomb guard ceilings checked via image.DecodeConfig before full decode.
	MaxDecodeDim    = 16384
	MaxDecodePixels = 64_000_000
)

var (
	// ErrEmptyImageData indicates empty input bytes passed to ResizeImage.
	ErrEmptyImageData = errors.New("image data is empty")
	// ErrImageTooLarge indicates input bytes exceed MaxImageInputBytes.
	ErrImageTooLarge = errors.New("image exceeds maximum input size")
	// ErrInvalidMaxDim indicates maxDim is outside [MinImageDim, MaxImageDim].
	ErrInvalidMaxDim = errors.New("maxDim out of range")
	// ErrUnsupportedImageFormat indicates an image format other than PNG, JPEG, GIF, or WebP.
	ErrUnsupportedImageFormat = errors.New("unsupported image format")
	// ErrImageBomb indicates decoded header dimensions exceed safe pixel or edge limits.
	ErrImageBomb = errors.New("image dimensions exceed safe decode limits")
)

// ResizedImage holds the encoded image bytes and dimension/format metadata.
type ResizedImage struct {
	Data           []byte
	MIMEType       string
	Width          int
	Height         int
	OriginalWidth  int
	OriginalHeight int
	OriginalFormat string
	Resized        bool
}

// ResizeImage validates and proportionally downscales PNG, JPEG, GIF, or WebP
// images so neither width nor height exceeds maxDim (default 1536, range [128, 4096]).
// Outputs PNG for PNG/GIF/WebP inputs and JPEG for JPEG inputs.
func ResizeImage(data []byte, maxDim int) (*ResizedImage, error) {
	maxDim, err := checkResizeArgs(data, maxDim)
	if err != nil {
		return nil, err
	}
	format, err := checkImageHeader(data)
	if err != nil {
		return nil, err
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode %s image: %w", format, err)
	}

	orig := src.Bounds().Size()
	dstW, dstH, resized := fitDimensions(orig.X, orig.Y, maxDim)
	if !resized && (format == "png" || format == "jpeg") {
		return preservedResult(data, format, orig), nil
	}
	target := scaleTarget(src, dstW, dstH, resized)

	encoded, mimeType, err := encodeTarget(target, format)
	if err != nil {
		return nil, err
	}

	return &ResizedImage{
		Data:           encoded,
		MIMEType:       mimeType,
		Width:          dstW,
		Height:         dstH,
		OriginalWidth:  orig.X,
		OriginalHeight: orig.Y,
		OriginalFormat: format,
		Resized:        resized,
	}, nil
}

func checkResizeArgs(data []byte, maxDim int) (int, error) {
	if len(data) == 0 {
		return 0, ErrEmptyImageData
	}
	if len(data) > MaxImageInputBytes {
		return 0, fmt.Errorf("%w: %d bytes exceeds %d bytes", ErrImageTooLarge, len(data), MaxImageInputBytes)
	}
	if maxDim == 0 {
		maxDim = DefaultMaxImageDim
	}
	if maxDim < MinImageDim || maxDim > MaxImageDim {
		return 0, fmt.Errorf("%w: %d not in [%d, %d]", ErrInvalidMaxDim, maxDim, MinImageDim, MaxImageDim)
	}
	return maxDim, nil
}

func checkImageHeader(data []byte) (string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("decode image header: %w", err)
	}
	switch format {
	case "png", "jpeg", "gif", "webp":
	default:
		return "", fmt.Errorf("%w: %q", ErrUnsupportedImageFormat, format)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return "", fmt.Errorf("%w: non-positive dimensions %dx%d", ErrImageBomb, cfg.Width, cfg.Height)
	}
	if cfg.Width > MaxDecodeDim || cfg.Height > MaxDecodeDim {
		return "", fmt.Errorf("%w: %dx%d exceeds edge limit %d", ErrImageBomb, cfg.Width, cfg.Height, MaxDecodeDim)
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxDecodePixels {
		return "", fmt.Errorf("%w: %dx%d exceeds pixel limit %d", ErrImageBomb, cfg.Width, cfg.Height, MaxDecodePixels)
	}
	return format, nil
}

func preservedResult(data []byte, format string, size image.Point) *ResizedImage {
	out := make([]byte, len(data))
	copy(out, data)
	mimeType := "image/png"
	if format == "jpeg" {
		mimeType = "image/jpeg"
	}
	return &ResizedImage{
		Data:           out,
		MIMEType:       mimeType,
		Width:          size.X,
		Height:         size.Y,
		OriginalWidth:  size.X,
		OriginalHeight: size.Y,
		OriginalFormat: format,
		Resized:        false,
	}
}

func scaleTarget(src image.Image, dstW, dstH int, resized bool) image.Image {
	if !resized {
		return src
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst
}

func encodeTarget(target image.Image, format string) ([]byte, string, error) {
	var encoded bytes.Buffer
	if format == "jpeg" {
		if err := jpeg.Encode(&encoded, target, &jpeg.Options{Quality: 85}); err != nil {
			return nil, "", fmt.Errorf("encode resized jpeg: %w", err)
		}
		return encoded.Bytes(), "image/jpeg", nil
	}
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&encoded, target); err != nil {
		return nil, "", fmt.Errorf("encode resized png: %w", err)
	}
	return encoded.Bytes(), "image/png", nil
}

func fitDimensions(w, h, maxDim int) (dstW, dstH int, resized bool) {
	if w <= maxDim && h <= maxDim {
		return w, h, false
	}
	if w >= h {
		dstW = maxDim
		dstH = max(1, int(math.Round(float64(h)*float64(maxDim)/float64(w))))
	} else {
		dstH = maxDim
		dstW = max(1, int(math.Round(float64(w)*float64(maxDim)/float64(h))))
	}
	return dstW, dstH, true
}
