package tray

import (
	"encoding/binary"
	"math"
)

const iconSize = 32

var (
	iconGreen  = buildCircleICO(0x22, 0xC5, 0x5E, 0x16, 0x65, 0x34)
	iconYellow = buildCircleICO(0xF5, 0x9E, 0x0B, 0x92, 0x40, 0x0E)
	iconRed    = buildCircleICO(0xEF, 0x44, 0x44, 0x99, 0x1B, 0x1B)
)

func IconGreen() []byte  { return append([]byte(nil), iconGreen...) }
func IconYellow() []byte { return append([]byte(nil), iconYellow...) }
func IconRed() []byte    { return append([]byte(nil), iconRed...) }

// buildCircleICO generates a 32x32 32-bit BGRA Windows .ico image containing an
// anti-aliased colored circle with a subtle dark border and soft highlight.
func buildCircleICO(fillR, fillG, fillB, borderR, borderG, borderB uint8) []byte {
	const (
		headerLen   = 6
		dirEntryLen = 16
		bmiLen      = 40
		xorLen      = iconSize * iconSize * 4
		andRowBytes = iconSize / 8 // 4 bytes per row (already 4-byte aligned)
		andLen      = iconSize * andRowBytes
		imgSize     = bmiLen + xorLen + andLen
	)

	buf := make([]byte, headerLen+dirEntryLen+imgSize)

	// ICONDIR header (6 bytes)
	binary.LittleEndian.PutUint16(buf[0:2], 0) // reserved
	binary.LittleEndian.PutUint16(buf[2:4], 1) // type: icon
	binary.LittleEndian.PutUint16(buf[4:6], 1) // count: 1 image

	// ICONDIRENTRY (16 bytes)
	entry := buf[headerLen : headerLen+dirEntryLen]
	entry[0] = iconSize
	entry[1] = iconSize
	entry[2] = 0 // color count
	entry[3] = 0 // reserved
	binary.LittleEndian.PutUint16(entry[4:6], 1)  // planes
	binary.LittleEndian.PutUint16(entry[6:8], 32) // bit count
	binary.LittleEndian.PutUint32(entry[8:12], uint32(imgSize))
	binary.LittleEndian.PutUint32(entry[12:16], uint32(headerLen+dirEntryLen))

	// BITMAPINFOHEADER (40 bytes)
	bmi := buf[headerLen+dirEntryLen : headerLen+dirEntryLen+bmiLen]
	binary.LittleEndian.PutUint32(bmi[0:4], bmiLen)
	binary.LittleEndian.PutUint32(bmi[4:8], iconSize)
	binary.LittleEndian.PutUint32(bmi[8:12], iconSize*2) // XOR + AND mask height
	binary.LittleEndian.PutUint16(bmi[12:14], 1)         // planes
	binary.LittleEndian.PutUint16(bmi[14:16], 32)        // biBitCount
	binary.LittleEndian.PutUint32(bmi[16:20], 0)         // BI_RGB
	binary.LittleEndian.PutUint32(bmi[20:24], uint32(xorLen+andLen))

	// Bottom-up BGRA pixel data.
	pixels := buf[headerLen+dirEntryLen+bmiLen : headerLen+dirEntryLen+bmiLen+xorLen]
	const (
		cx          = 15.5
		cy          = 15.5
		outerRadius = 13.0
		innerRadius = 10.6
	)

	for y := 0; y < iconSize; y++ {
		// BMP rows are stored bottom-up, so invert y for top-down shading.
		topY := float64(iconSize - 1 - y)
		for x := 0; x < iconSize; x++ {
			dx := float64(x) - cx
			dy := topY - cy
			dist := math.Sqrt(dx*dx + dy*dy)

			// Outer anti-aliased alpha edge.
			alpha := clamp01(outerRadius + 0.5 - dist)
			if alpha <= 0 {
				continue
			}

			// Blend fill and border color smoothly.
			fillMix := clamp01(innerRadius + 0.5 - dist)
			r := lerp(float64(borderR), float64(fillR), fillMix)
			g := lerp(float64(borderG), float64(fillG), fillMix)
			b := lerp(float64(borderB), float64(fillB), fillMix)

			// Subtle top-left specular highlight inside fill.
			if fillMix > 0 {
				hx := float64(x) - (cx - 4.0)
				hy := topY - (cy - 4.0)
				hdist := math.Sqrt(hx*hx + hy*hy)
				hl := clamp01(1.0 - hdist/7.0) * 0.28 * fillMix
				r = lerp(r, 255, hl)
				g = lerp(g, 255, hl)
				b = lerp(b, 255, hl)
			}

			off := (y*iconSize + x) * 4
			pixels[off+0] = uint8(math.Round(b))
			pixels[off+1] = uint8(math.Round(g))
			pixels[off+2] = uint8(math.Round(r))
			pixels[off+3] = uint8(math.Round(alpha * 255))
		}
	}

	// AND mask stays all 0 because alpha channel handles transparency.
	return buf
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func lerp(a, b, t float64) float64 {
	return a + (b-a)*t
}
