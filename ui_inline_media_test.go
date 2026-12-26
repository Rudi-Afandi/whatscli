// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PalWorks/whatscli/config"
	"github.com/PalWorks/whatscli/messages"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

func makeTestImage(w, h int, top, bot color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		c := top
		if y >= h/2 {
			c = bot
		}
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func writeTestPNG(t *testing.T, dir, name string, img image.Image) string {
	t.Helper()
	p := filepath.Join(dir, name)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}
	return p
}

// minimal1x1VP8LPayload returns a valid 1x1 lossless WebP (VP8L) bitstream
// payload (a single opaque pixel), used to test static and animated WebP
// container handling without external fixtures.
func minimal1x1VP8LPayload() []byte {
	// VP8L signature 0x2f + 14-bit width-1 (0) + 14-bit height-1 (0) +
	// 1-bit alpha (0) + 3-bit version (0) = 5 bytes, followed by minimal
	// Huffman-coded 1x1 black pixel (no transforms, no color cache, 5 simple
	// 1-symbol prefix codes all with symbol 0, then no extra bits).
	// Verified against golang.org/x/image/webp.
	return []byte{
		0x2f, 0x00, 0x00, 0x00, 0x00,
		0x07, 0x10, 0x11, 0x11, 0x88, 0x88, 0xfe, 0x07, 0x00,
	}
}

func buildAnimatedWebPFixture(vp8l []byte) []byte {
	var anmf bytes.Buffer
	// 16-byte ANMF header: X=0, Y=0, W-1=0, H-1=0, duration=100, flags=0.
	anmf.Write([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 100, 0, 0, 0})
	// Inner VP8L chunk.
	anmf.WriteString("VP8L")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(vp8l)))
	anmf.Write(sz[:])
	anmf.Write(vp8l)
	if len(vp8l)%2 == 1 {
		anmf.WriteByte(0)
	}

	var body bytes.Buffer
	body.WriteString("WEBP")
	// VP8X with animation flag (0x02).
	body.WriteString("VP8X")
	binary.LittleEndian.PutUint32(sz[:], 10)
	body.Write(sz[:])
	body.Write([]byte{0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	// ANIM chunk (6 bytes).
	body.WriteString("ANIM")
	binary.LittleEndian.PutUint32(sz[:], 6)
	body.Write(sz[:])
	body.Write([]byte{0, 0, 0, 0, 0, 0})
	// ANMF chunk.
	body.WriteString("ANMF")
	binary.LittleEndian.PutUint32(sz[:], uint32(anmf.Len()))
	body.Write(sz[:])
	body.Write(anmf.Bytes())
	if anmf.Len()%2 == 1 {
		body.WriteByte(0)
	}

	var out bytes.Buffer
	out.WriteString("RIFF")
	binary.LittleEndian.PutUint32(sz[:], uint32(body.Len()))
	out.Write(sz[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func TestDetectGraphicsProtocol(t *testing.T) {
	envOf := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	tests := []struct {
		name string
		mode string
		env  map[string]string
		want graphicsProtocol
	}{
		{"explicit off", "off", map[string]string{"TERM_PROGRAM": "ghostty"}, protoNone},
		{"explicit halfblock", "halfblock", map[string]string{"TERM_PROGRAM": "ghostty"}, protoHalfBlock},
		{"explicit kitty", "kitty", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, protoKitty},
		{"explicit iterm2", "iterm2", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, protoITerm2},
		{"auto ghostty", "auto", map[string]string{"TERM_PROGRAM": "ghostty"}, protoKitty},
		{"auto kitty window", "auto", map[string]string{"KITTY_WINDOW_ID": "1"}, protoKitty},
		{"auto wezterm", "auto", map[string]string{"TERM_PROGRAM": "WezTerm"}, protoKitty},
		{"auto iterm2 term_program", "auto", map[string]string{"TERM_PROGRAM": "iTerm.app"}, protoITerm2},
		{"auto iterm2 lc_terminal", "auto", map[string]string{"LC_TERMINAL": "iTerm2"}, protoITerm2},
		{"auto apple terminal fallback", "auto", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, protoHalfBlock},
		{"auto tmux forces halfblock", "auto", map[string]string{"TERM_PROGRAM": "ghostty", "TMUX": "/tmp/tmux-1000/default"}, protoHalfBlock},
		{"auto screen forces halfblock", "auto", map[string]string{"TERM_PROGRAM": "iTerm.app", "STY": "1234.pts"}, protoHalfBlock},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detectGraphicsProtocol(tt.mode, envOf(tt.env)); got != tt.want {
				t.Errorf("detectGraphicsProtocol(%q) = %v, want %v", tt.mode, got, tt.want)
			}
		})
	}
}

func TestCalcInlineCellSize(t *testing.T) {
	tests := []struct {
		name             string
		imgW, imgH       int
		maxCols, maxRows int
		wantCols         int
		wantRows         int
	}{
		{"square sticker 512x512", 512, 512, 16, 8, 16, 8},
		{"landscape 16:9", 1600, 900, 36, 14, 36, 10},
		{"portrait 9:16", 900, 1600, 36, 14, 16, 14},
		{"tiny image not upscaled", 4, 4, 36, 14, 4, 2},
		{"invalid dimensions", 0, 100, 36, 14, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, r := calcInlineCellSize(tt.imgW, tt.imgH, tt.maxCols, tt.maxRows)
			if c != tt.wantCols || r != tt.wantRows {
				t.Errorf("calcInlineCellSize(%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
					tt.imgW, tt.imgH, tt.maxCols, tt.maxRows, c, r, tt.wantCols, tt.wantRows)
			}
		})
	}
}

func TestDecodeInlineImageBytes_Formats(t *testing.T) {
	src := makeTestImage(16, 16, color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 0, 255, 255})

	var pngBuf, jpgBuf, gifBuf bytes.Buffer
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpgBuf, src, nil); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&gifBuf, src, nil); err != nil {
		t.Fatal(err)
	}
	animWebP := buildAnimatedWebPFixture(minimal1x1VP8LPayload())

	for name, data := range map[string][]byte{
		"png":           pngBuf.Bytes(),
		"jpeg":          jpgBuf.Bytes(),
		"gif":           gifBuf.Bytes(),
		"animated webp": animWebP,
	} {
		t.Run(name, func(t *testing.T) {
			img, err := decodeInlineImageBytes(data)
			if err != nil {
				t.Fatalf("decodeInlineImageBytes(%s): %v", name, err)
			}
			if img.Bounds().Dx() <= 0 || img.Bounds().Dy() <= 0 {
				t.Fatalf("unexpected bounds %v", img.Bounds())
			}
		})
	}

	if _, err := decodeInlineImageBytes([]byte("not an image")); err == nil {
		t.Error("expected error for invalid image bytes")
	}
}

func TestDecodeInlineImageFile_PathContainment(t *testing.T) {
	allowed := t.TempDir()
	outside := t.TempDir()
	img := makeTestImage(8, 8, color.NRGBA{10, 20, 30, 255}, color.NRGBA{40, 50, 60, 255})

	insidePath := writeTestPNG(t, allowed, "ok.png", img)
	outsidePath := writeTestPNG(t, outside, "nope.png", img)

	if _, err := decodeInlineImageFile(insidePath, allowed); err != nil {
		t.Fatalf("inside file should decode: %v", err)
	}
	if _, err := decodeInlineImageFile(outsidePath, allowed); err == nil {
		t.Fatal("outside file must be rejected by ResolveFileWithin")
	}
}

func TestRenderHalfBlockLines_TransparencyAndWidths(t *testing.T) {
	// 4x4 image: top 2 rows transparent, bottom 2 rows opaque green on left 2 cols,
	// top-left 2x2 opaque red when tested separately.
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	// Row 0..1 (top half of cell row 0): cols 0..1 red, cols 2..3 transparent.
	// Row 2..3 (cell row 1): cols 0..1 transparent on row 2, green on row 3.
	for x := 0; x < 2; x++ {
		img.SetNRGBA(x, 0, color.NRGBA{255, 0, 0, 255})
		img.SetNRGBA(x, 1, color.NRGBA{0, 0, 255, 255})
		img.SetNRGBA(x, 3, color.NRGBA{0, 255, 0, 255})
	}

	lines := renderHalfBlockLines(img, 4, 2, 0, 0, 0)
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	for i, line := range lines {
		if w := tview.TaggedStringWidth(line); w != 4 {
			t.Errorf("line %d visual width = %d, want 4 (%q)", i, w, line)
		}
	}
	if !strings.Contains(lines[0], "▀") {
		t.Errorf("expected upper half block in row 0: %q", lines[0])
	}
	if !strings.Contains(lines[1], "▄") {
		t.Errorf("expected lower half block for bottom-only pixel in row 1: %q", lines[1])
	}
	if !strings.Contains(lines[0], "[-:-]") {
		t.Errorf("expected style reset on styled row 0: %q", lines[0])
	}
}

func TestRenderMessagesLayout_InlineHalfBlockAndNative(t *testing.T) {
	dir := t.TempDir()
	photo := writeTestPNG(t, dir, "photo.png", makeTestImage(100, 100, color.NRGBA{200, 100, 50, 255}, color.NRGBA{50, 100, 200, 255}))
	sticker := writeTestPNG(t, dir, "sticker.png", makeTestImage(64, 64, color.NRGBA{0, 0, 0, 0}, color.NRGBA{255, 255, 0, 255}))

	origGeneral := *config.Config.General
	origEnv := inlineEnvLookup
	t.Cleanup(func() {
		*config.Config.General = origGeneral
		inlineEnvLookup = origEnv
		clearInlineMediaCache()
	})

	config.Config.General.PreviewPath = dir
	config.Config.General.DownloadPath = dir
	config.Config.General.InlineImageWidth = 20
	config.Config.General.InlineImageHeight = 6
	config.Config.General.InlineStickerHeight = 4

	ts := uint64(time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local).Unix())
	msgs := []messages.Message{
		{Id: "m1", ContactId: "a@s", ContactShort: "Dinda", Timestamp: ts, Text: "Lihat ini"},
		{Id: "m2", ContactId: "a@s", ContactShort: "Dinda", Timestamp: ts + 5, Text: "[IMAGE] Sunset", MediaKind: messages.MediaKindImage, LocalPath: photo},
		{Id: "m3", FromMe: true, Timestamp: ts + 70, Text: "[STICKER]", MediaKind: messages.MediaKindSticker, LocalPath: sticker},
	}

	// 1. Half-block mode: renders half-blocks, zero native slots.
	clearInlineMediaCache()
	config.Config.General.InlineMedia = "halfblock"
	text, slots := renderMessagesLayout(msgs, 60)
	if len(slots) != 0 {
		t.Fatalf("halfblock mode should have 0 native slots, got %d", len(slots))
	}
	if !strings.Contains(text, "▀") || !strings.Contains(text, "Sunset") || !strings.Contains(text, "[STICKER[]") {
		t.Errorf("unexpected halfblock output:\n%s", text)
	}

	// 2. Kitty mode: produces exact placement slots aligned with TextView lines.
	clearInlineMediaCache()
	config.Config.General.InlineMedia = "kitty"
	text, slots = renderMessagesLayout(msgs, 60)
	if len(slots) != 2 {
		t.Fatalf("kitty mode should produce 2 placement slots, got %d", len(slots))
	}
	// Line 0: header "Dinda:"
	// Line 1: "Lihat ini"
	// Line 2..7: m2 image (grouped under Dinda, 12x6 square for maxRows=6)
	// Line 8: "Sunset"
	// Line 9: blank separator before Me:
	// Line 10: header "Me:"
	// Line 11..14: m3 sticker (8x4 square for maxRows=4)
	// Line 15: "[STICKER]"
	if slots[0].msgID != "m2" || slots[0].lineStart != 2 || slots[0].colOffset != 0 || slots[0].rows != 6 {
		t.Errorf("unexpected slot 0: %+v", slots[0])
	}
	if slots[1].msgID != "m3" || slots[1].lineStart != 11 || slots[1].rows != 4 {
		t.Errorf("unexpected slot 1: %+v", slots[1])
	}
	// Outgoing sticker must be right-aligned (colOffset > 0).
	if slots[1].colOffset <= 0 {
		t.Errorf("outgoing sticker slot should be right-aligned, got colOffset=%d", slots[1].colOffset)
	}
	if len(slots[0].entry.pngData) == 0 || len(slots[1].entry.pngData) == 0 {
		t.Error("expected PNG payload on native slots")
	}

	// 3. Off mode: plain text only.
	clearInlineMediaCache()
	config.Config.General.InlineMedia = "off"
	text, slots = renderMessagesLayout(msgs, 60)
	if len(slots) != 0 {
		t.Errorf("off mode should have 0 slots, got %d", len(slots))
	}
	if strings.Contains(text, "▀") || !strings.Contains(text, "[IMAGE[] Sunset") {
		t.Errorf("off mode should keep plain [IMAGE] Sunset, got:\n%s", text)
	}
}

func TestComputeVisiblePlacements_ScrollingAndClipping(t *testing.T) {
	entry := &inlineRenderEntry{
		cols:       10,
		rows:       6,
		pngData:    []byte("png"),
		pngW:       160,
		pngH:       192,
		graphicsID: 7,
	}
	slots := []mediaPlacementSlot{
		{msgID: "m1", lineStart: 4, colOffset: 2, cols: 10, rows: 6, entry: entry},
	}

	// Fully visible: viewport lines [0..20) at screen (30, 1).
	vis := computeVisiblePlacements(slots, 30, 1, 50, 20, 0, 0)
	if len(vis) != 1 || vis[0].screenX != 32 || vis[0].screenY != 5 || vis[0].rows != 6 || vis[0].srcY != 0 || vis[0].srcH != 192 {
		t.Fatalf("full visible got %+v", vis)
	}

	// Top 2 rows scrolled off (scrollRow=6): visible rows = 4, screenY = viewY (1), srcY = 2*192/6 = 64, srcH = 4*192/6 = 128.
	vis = computeVisiblePlacements(slots, 30, 1, 50, 20, 6, 0)
	if len(vis) != 1 || vis[0].screenY != 1 || vis[0].rows != 4 || vis[0].clipTop != 2 || vis[0].srcY != 64 || vis[0].srcH != 128 {
		t.Fatalf("top-clipped got %+v", vis)
	}

	// Bottom 3 rows clipped off (viewH=7, scrollRow=0 -> viewport [0..7), slot [4..10) -> visible [4..7) = 3 rows).
	vis = computeVisiblePlacements(slots, 30, 1, 50, 7, 0, 0)
	if len(vis) != 1 || vis[0].screenY != 5 || vis[0].rows != 3 || vis[0].srcY != 0 || vis[0].srcH != 96 {
		t.Fatalf("bottom-clipped got %+v", vis)
	}

	// Completely scrolled out of view.
	vis = computeVisiblePlacements(slots, 30, 1, 50, 10, 12, 0)
	if len(vis) != 0 {
		t.Fatalf("out-of-view should be empty, got %+v", vis)
	}
}

func TestGraphicsManager_KittyAndITerm2(t *testing.T) {
	dir := t.TempDir()
	imgPath := writeTestPNG(t, dir, "cat.png", makeTestImage(64, 64, color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 255, 0, 255}))

	origGeneral := *config.Config.General
	origCtx := ctx
	origShowing := showingChat
	origSlots := renderedMediaSlots
	origOverlay := overlayName
	t.Cleanup(func() {
		*config.Config.General = origGeneral
		ctx = origCtx
		showingChat = origShowing
		renderedMediaSlots = origSlots
		overlayName = origOverlay
		clearInlineMediaCache()
	})

	config.Config.General.PreviewPath = dir
	config.Config.General.DownloadPath = dir
	config.Config.General.InlineMedia = "kitty"

	tv := tview.NewTextView().SetDynamicColors(true).SetRegions(true)
	tv.SetRect(10, 2, 50, 12)
	input := tview.NewInputField()
	ctx = &AppContext{TextView: tv, TextInput: input}
	showingChat = true
	overlayName = ""

	entry := getOrRenderInlineMedia(imgPath, 10, 6, protoKitty, dir)
	if entry == nil || len(entry.pngData) == 0 {
		t.Fatal("expected kitty entry with PNG data")
	}
	renderedMediaSlots = []mediaPlacementSlot{
		{msgID: "m1", lineStart: 1, colOffset: 0, cols: entry.cols, rows: entry.rows, entry: entry},
	}

	simScreen := tcell.NewSimulationScreen("UTF-8")
	if err := simScreen.Init(); err != nil {
		t.Fatal(err)
	}
	defer simScreen.Fini()

	mgr := &graphicsManager{transmitted: make(map[uint32]bool)}
	var out bytes.Buffer

	// Frame 1: transmits + places image.
	mgr.flush(simScreen, &out)
	s1 := out.String()
	if !strings.Contains(s1, "\x1b_Ga=t,f=100,t=d,i=") || !strings.Contains(s1, "q=2") {
		t.Errorf("frame 1 should transmit with q=2, got %q", s1)
	}
	if !strings.Contains(s1, "\x1b_Ga=p,i=") || !strings.Contains(s1, "C=1,q=2") {
		t.Errorf("frame 1 should place with C=1,q=2, got %q", s1)
	}

	// Frame 2: unchanged -> zero bytes written.
	out.Reset()
	mgr.flush(simScreen, &out)
	if out.Len() != 0 {
		t.Errorf("unchanged frame should write 0 bytes, got %d", out.Len())
	}

	// Frame 3: overlay opens -> clears visible placements.
	overlayName = "help"
	out.Reset()
	mgr.flush(simScreen, &out)
	if !strings.Contains(out.String(), "\x1b_Ga=d,d=a,q=2\x1b\\") {
		t.Errorf("overlay open should clear placements, got %q", out.String())
	}

	// Frame 4: overlay closes -> re-places WITHOUT re-transmitting.
	overlayName = ""
	out.Reset()
	mgr.flush(simScreen, &out)
	s4 := out.String()
	if strings.Contains(s4, "a=t,") {
		t.Errorf("cached kitty image should not be re-transmitted: %q", s4)
	}
	if !strings.Contains(s4, "\x1b_Ga=p,i=") {
		t.Errorf("closing overlay should re-place image: %q", s4)
	}

	// Cleanup frees all images in terminal memory.
	out.Reset()
	mgr.cleanup(&out)
	if !strings.Contains(out.String(), "\x1b_Ga=d,d=A,q=2\x1b\\") {
		t.Errorf("cleanup should delete all kitty images, got %q", out.String())
	}

	// iTerm2 protocol check.
	clearInlineMediaCache()
	config.Config.General.InlineMedia = "iterm2"
	itEntry := getOrRenderInlineMedia(imgPath, 10, 6, protoITerm2, dir)
	if itEntry == nil || itEntry.decodedImg == nil {
		t.Fatal("expected iterm2 entry with decoded image")
	}
	renderedMediaSlots = []mediaPlacementSlot{
		{msgID: "m1", lineStart: 1, colOffset: 0, cols: itEntry.cols, rows: itEntry.rows, entry: itEntry},
	}
	mgr2 := &graphicsManager{transmitted: make(map[uint32]bool)}
	out.Reset()
	mgr2.flush(simScreen, &out)
	if !strings.Contains(out.String(), "\x1b]1337;File=inline=1;") {
		t.Errorf("expected iTerm2 OSC 1337 sequence, got %q", out.String())
	}
}
