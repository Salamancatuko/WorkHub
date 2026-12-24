package tray

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestIconsValidICOAndDistinctColors(t *testing.T) {
	green := IconGreen()
	yellow := IconYellow()
	red := IconRed()

	expectedLen := 6 + 16 + 40 + 32*32*4 + 32*4
	for name, data := range map[string][]byte{"green": green, "yellow": yellow, "red": red} {
		if len(data) != expectedLen {
			t.Fatalf("%s icon length = %d, want %d", name, len(data), expectedLen)
		}
		if binary.LittleEndian.Uint16(data[2:4]) != 1 {
			t.Fatalf("%s icon type != 1", name)
		}
		if binary.LittleEndian.Uint16(data[4:6]) != 1 {
			t.Fatalf("%s icon count != 1", name)
		}
		if data[6] != 32 || data[7] != 32 {
			t.Fatalf("%s icon dimensions = %dx%d, want 32x32", name, data[6], data[7])
		}
		biHeight := binary.LittleEndian.Uint32(data[6+16+8 : 6+16+12])
		if biHeight != 64 {
			t.Fatalf("%s biHeight = %d, want 64", name, biHeight)
		}
		biBitCount := binary.LittleEndian.Uint16(data[6+16+14 : 6+16+16])
		if biBitCount != 32 {
			t.Fatalf("%s biBitCount = %d, want 32", name, biBitCount)
		}
	}

	if bytes.Equal(green, yellow) || bytes.Equal(green, red) || bytes.Equal(yellow, red) {
		t.Fatalf("expected green, yellow, and red icons to have distinct pixel data")
	}

	// Sample center pixel (16, 16) alpha == 255 for all icons.
	centerOff := 6 + 16 + 40 + (16*32+16)*4
	for name, data := range map[string][]byte{"green": green, "yellow": yellow, "red": red} {
		if data[centerOff+3] != 255 {
			t.Fatalf("%s center pixel alpha = %d, want 255", name, data[centerOff+3])
		}
	}
}
