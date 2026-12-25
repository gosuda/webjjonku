package webclient

import (
	"bytes"
	"fmt"

	"github.com/ironpark/ggui"
)

// ParseFont reads a font file or one face of a font collection.
func ParseFont(data []byte, face int) (*ggui.Font, error) {
	if !bytes.HasPrefix(data, []byte("ttcf")) {
		return ggui.LoadFont(data)
	}
	fonts, err := ggui.LoadFontCollection(data)
	if err != nil {
		return nil, err
	}
	if face < 0 || face >= len(fonts) {
		return nil, fmt.Errorf("the font collection has no face %d", face)
	}
	return fonts[face], nil
}
