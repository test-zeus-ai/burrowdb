package filesystem_test

import (
	"bytes"
	"encoding/binary"
	"image"
	"testing"

	_ "github.com/disintegration/imaging" // registers the TIFF decoder in the server too
)

// GHSA-q7pp-wcgr-pffx: imaging panics on a paletted image with an index outside its palette, and has no fixed release.
// It scans pixels in goroutines of its own, where CreateThumb cannot recover, so the decoder has to reject such a file.
func TestTIFFWithAnIndexOutsideItsPaletteIsRejected(t *testing.T) {
	const size, colors, colorMap = 8, 2, 8 + 2 + 9*12 + 4

	var file bytes.Buffer
	write := func(values ...any) {
		for _, v := range values {
			if err := binary.Write(&file, binary.LittleEndian, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	entry := func(tag, kind uint16, count, value uint32) { write(tag, kind, count, value) }

	write([]byte("II*\x00"), uint32(8), uint16(9))
	entry(256, 3, 1, size)                             // width
	entry(257, 3, 1, size)                             // height
	entry(258, 3, 1, 8)                                // bits per sample
	entry(259, 3, 1, 1)                                // no compression
	entry(262, 3, 1, 3)                                // paletted
	entry(273, 4, 1, colorMap+colors*3*2)              // offset of the pixels
	entry(278, 3, 1, size)                             // rows per strip
	entry(279, 4, 1, size*size)                        // length of the pixels
	entry(320, 3, colors*3, colorMap)                  // palette
	write(uint32(0), make([]byte, colors*3*2))         // no more directories, palette
	write(bytes.Repeat([]byte{colors + 1}, size*size)) // every pixel is outside the palette

	if _, format, err := image.Decode(&file); format != "tiff" || err == nil {
		t.Fatalf("expected the TIFF decoder to reject the file, got format %q and error %v", format, err)
	}
}
