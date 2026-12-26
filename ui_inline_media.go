// SPDX-License-Identifier: AGPL-3.0-only

package main

// ui_inline_media.go: pure-Go image and WebP (including animated sticker first
// frame) decoding, cell sizing, Unicode half-block TrueColor rendering, and
// bounded in-memory caching for inline chat images and stickers.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
	"os"
	"strings"
	"sync"

	"github.com/PalWorks/whatscli/config"
	"github.com/PalWorks/whatscli/messages"
	"github.com/gdamore/tcell/v2"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

// graphicsProtocol selects how inline images and stickers are drawn.
type graphicsProtocol int

const (
	protoNone      graphicsProtocol = iota // inline media disabled
	protoHalfBlock                         // pure-Go TrueColor Unicode half-blocks
	protoKitty                             // Kitty Graphics Protocol (Kitty, Ghostty, WezTerm)
	protoITerm2                            // iTerm2 Inline Images Protocol (OSC 1337)
)

const (
	maxInlineMediaBytes   = 20 * 1024 * 1024 // 20 MB cap before reading file into memory
	maxInlineDimension    = 8192             // reject pathological image dimensions
	maxInlinePixels       = 40_000_000       // ~40 MP cap against decompression bombs
	maxInlineCacheEntries = 64               // bounded in-memory render cache
	nativeCellPixelW      = 16               // target pixels per cell column for native graphics
	nativeCellPixelH      = 32               // target pixels per cell row for native graphics
	maxNativePixelDim     = 640              // cap resized PNG dimension for fast terminal transfer
)

// Test seam for terminal environment detection; nil uses os.Getenv.
var inlineEnvLookup func(string) string

// detectGraphicsProtocol resolves the effective rendering protocol from the
// configured mode ("auto", "kitty", "iterm2", "halfblock", "off") and terminal
// environment variables.
func detectGraphicsProtocol(mode string, getenv func(string) string) graphicsProtocol {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "off", "false", "0", "none":
		return protoNone
	case "halfblock", "ansi", "unicode":
		return protoHalfBlock
	case "kitty":
		return protoKitty
	case "iterm2", "iterm":
		return protoITerm2
	}

	// Auto mode: avoid raw terminal graphics inside tmux/screen by default
	// because passthrough is usually off and corrupts panes.
	if getenv("TMUX") != "" || getenv("STY") != "" {
		return protoHalfBlock
	}

	termProg := strings.ToLower(getenv("TERM_PROGRAM"))
	term := strings.ToLower(getenv("TERM"))
	lcTerm := strings.ToLower(getenv("LC_TERMINAL"))

	if getenv("KITTY_WINDOW_ID") != "" ||
		strings.Contains(term, "kitty") ||
		termProg == "ghostty" ||
		strings.Contains(term, "ghostty") ||
		termProg == "wezterm" {
		return protoKitty
	}
	if termProg == "iterm.app" || lcTerm == "iterm2" {
		return protoITerm2
	}
	return protoHalfBlock
}

// activeGraphicsProtocol returns the current effective inline media protocol.
func activeGraphicsProtocol() graphicsProtocol {
	return detectGraphicsProtocol(config.Config.General.InlineMedia, inlineEnvLookup)
}

// isInlineMediaMessage reports whether msg is a non-revoked image or sticker
// with a local file path recorded.
func isInlineMediaMessage(msg *messages.Message) bool {
	if msg == nil || msg.LocalPath == "" || msg.Text == messages.RevokedText {
		return false
	}
	return msg.MediaKind == messages.MediaKindImage || msg.MediaKind == messages.MediaKindSticker
}

// inlineMediaBounds returns the maximum (cols, rows) allowed for an image or
// sticker inside a message bubble of maxMsg columns.
func inlineMediaBounds(isSticker bool, maxMsg int) (maxCols, maxRows int) {
	cfgCols := config.Config.General.InlineImageWidth
	if cfgCols <= 0 {
		cfgCols = 36
	}
	maxCols = cfgCols
	if maxMsg > 0 && maxCols > maxMsg {
		maxCols = maxMsg
	}
	if maxCols < 8 {
		maxCols = 8
	}

	if isSticker {
		maxRows = config.Config.General.InlineStickerHeight
		if maxRows <= 0 {
			maxRows = 8
		}
		// Stickers are roughly square; cap width to ~2*rows so they stay compact.
		if stickerMaxCols := maxRows * 2; maxCols > stickerMaxCols {
			maxCols = stickerMaxCols
		}
	} else {
		maxRows = config.Config.General.InlineImageHeight
		if maxRows <= 0 {
			maxRows = 14
		}
	}
	return maxCols, maxRows
}

// calcInlineCellSize computes (cols, rows) preserving the image aspect ratio
// assuming terminal cells are ~1:2 (width:height).
func calcInlineCellSize(imgW, imgH, maxCols, maxRows int) (cols, rows int) {
	if imgW <= 0 || imgH <= 0 || maxCols <= 0 || maxRows <= 0 {
		return 0, 0
	}
	maxPxW := float64(maxCols)
	maxPxH := float64(maxRows * 2)
	scale := math.Min(maxPxW/float64(imgW), maxPxH/float64(imgH))
	if scale > 1.0 {
		scale = 1.0
	}
	pxW := int(math.Round(float64(imgW) * scale))
	pxH := int(math.Round(float64(imgH) * scale))

	cols = pxW
	rows = (pxH + 1) / 2
	if cols < 2 {
		cols = 2
	}
	if cols > maxCols {
		cols = maxCols
	}
	if rows < 1 {
		rows = 1
	}
	if rows > maxRows {
		rows = maxRows
	}
	return cols, rows
}

// decodeInlineImageFile validates path containment inside dirs, checks file
// size, and decodes JPEG, PNG, GIF, static WebP, or the first frame of an
// animated WebP sticker.
func decodeInlineImageFile(path string, dirs ...string) (image.Image, error) {
	resolved, err := messages.ResolveFileWithin(path, dirs...)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", resolved)
	}
	if fi.Size() <= 0 || fi.Size() > maxInlineMediaBytes {
		return nil, fmt.Errorf("inline image size %d out of bounds", fi.Size())
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, err
	}
	return decodeInlineImageBytes(data)
}

// decodeInlineImageBytes decodes PNG, JPEG, GIF, static WebP, and animated
// WebP (first frame) while guarding against oversized image dimensions.
func decodeInlineImageBytes(data []byte) (image.Image, error) {
	if len(data) == 0 {
		return nil, errors.New("empty image data")
	}

	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if err := checkImageDimensions(cfg.Width, cfg.Height); err != nil {
			return nil, err
		}
		if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
			return img, nil
		}
	}

	// Animated WebP stickers fail standard webp.Decode because of ANIM/ANMF
	// chunks. Extract the first ANMF frame into a standalone static WebP.
	if frame, ok := extractFirstWebPFrame(data); ok {
		cfg, err := webp.DecodeConfig(bytes.NewReader(frame))
		if err != nil {
			return nil, fmt.Errorf("decode animated webp config: %w", err)
		}
		if err := checkImageDimensions(cfg.Width, cfg.Height); err != nil {
			return nil, err
		}
		img, err := webp.Decode(bytes.NewReader(frame))
		if err != nil {
			return nil, fmt.Errorf("decode animated webp frame: %w", err)
		}
		return img, nil
	}

	return nil, errors.New("unsupported or corrupt image format")
}

func checkImageDimensions(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("invalid image dimensions %dx%d", w, h)
	}
	if w > maxInlineDimension || h > maxInlineDimension || int64(w)*int64(h) > maxInlinePixels {
		return fmt.Errorf("image dimensions %dx%d exceed inline limit", w, h)
	}
	return nil
}

// extractFirstWebPFrame extracts the first ANMF frame from an animated RIFF
// WebP container and wraps its inner ALPH + VP8/VP8L sub-chunks into a valid
// static RIFF WebP container suitable for golang.org/x/image/webp.
func extractFirstWebPFrame(data []byte) ([]byte, bool) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, false
	}
	pos := 12
	for pos+8 <= len(data) {
		fourCC := string(data[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		payloadStart := pos + 8
		payloadEnd := payloadStart + chunkSize
		if chunkSize < 0 || payloadEnd > len(data) {
			return nil, false
		}
		if fourCC == "ANMF" && chunkSize > 16 {
			anmf := data[payloadStart:payloadEnd]
			wMinus1 := anmf[6:9]
			hMinus1 := anmf[9:12]
			return buildStaticWebPFromSubchunks(anmf[16:], wMinus1, hMinus1)
		}
		pos = payloadEnd
		if chunkSize%2 == 1 {
			pos++
		}
	}
	return nil, false
}

// buildStaticWebPFromSubchunks wraps ANMF frame sub-chunks (optional ALPH +
// VP8 or VP8L) into a standalone static RIFF/WEBP container.
func buildStaticWebPFromSubchunks(sub, wMinus1, hMinus1 []byte) ([]byte, bool) {
	var alphChunk, imageChunk []byte
	pos := 0
	for pos+8 <= len(sub) {
		fourCC := string(sub[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(sub[pos+4 : pos+8]))
		end := pos + 8 + size
		if size < 0 || end > len(sub) {
			break
		}
		chunkEnd := end
		if size%2 == 1 && chunkEnd < len(sub) {
			chunkEnd++
		}
		raw := make([]byte, 0, end-pos+1)
		raw = append(raw, sub[pos:end]...)
		if size%2 == 1 {
			raw = append(raw, 0)
		}
		switch fourCC {
		case "ALPH":
			if alphChunk == nil {
				alphChunk = raw
			}
		case "VP8 ", "VP8L":
			if imageChunk == nil {
				imageChunk = raw
			}
		}
		pos = end
		if size%2 == 1 {
			pos++
		}
	}
	if imageChunk == nil {
		return nil, false
	}

	var body bytes.Buffer
	body.WriteString("WEBP")
	if alphChunk != nil {
		// VP8X header with alpha flag (bit 4 = 0x10).
		body.WriteString("VP8X")
		var sz [4]byte
		binary.LittleEndian.PutUint32(sz[:], 10)
		body.Write(sz[:])
		body.WriteByte(0x10)
		body.Write([]byte{0, 0, 0})
		body.Write(wMinus1[:3])
		body.Write(hMinus1[:3])
		body.Write(alphChunk)
	}
	body.Write(imageChunk)

	var out bytes.Buffer
	out.WriteString("RIFF")
	var riffSize [4]byte
	binary.LittleEndian.PutUint32(riffSize[:], uint32(body.Len()))
	out.Write(riffSize[:])
	out.Write(body.Bytes())
	return out.Bytes(), true
}

// configuredBackgroundRGB returns the RGB tuple for config.Config.Colors.Background.
func configuredBackgroundRGB() (uint8, uint8, uint8) {
	c, ok := tcell.ColorNames[config.Config.Colors.Background]
	if !ok {
		return 0, 0, 0
	}
	r, g, b := c.RGB()
	if r < 0 || g < 0 || b < 0 {
		return 0, 0, 0
	}
	return uint8(r), uint8(g), uint8(b)
}

// renderHalfBlockLines scales img to (cols, rows*2) and renders it as rows
// lines of tview-tagged Unicode half-blocks (▀ / ▄) with 24-bit TrueColor.
// Transparent pixels (common in stickers) leave the terminal background untouched.
func renderHalfBlockLines(img image.Image, cols, rows int, bgR, bgG, bgB uint8) []string {
	if img == nil || cols <= 0 || rows <= 0 {
		return nil
	}
	dst := image.NewNRGBA(image.Rect(0, 0, cols, rows*2))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), xdraw.Over, nil)

	const alphaOpaqueThreshold = 32

	composite := func(c color.NRGBA) (hex string, opaque bool) {
		if c.A < alphaOpaqueThreshold {
			return "", false
		}
		if c.A == 255 {
			return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B), true
		}
		a := uint32(c.A)
		inv := 255 - a
		r := (uint32(c.R)*a + uint32(bgR)*inv + 127) / 255
		g := (uint32(c.G)*a + uint32(bgG)*inv + 127) / 255
		b := (uint32(c.B)*a + uint32(bgB)*inv + 127) / 255
		return fmt.Sprintf("#%02x%02x%02x", r, g, b), true
	}

	lines := make([]string, rows)
	for r := 0; r < rows; r++ {
		var sb strings.Builder
		curFG, curBG := "-", "-"
		styled := false
		for c := 0; c < cols; c++ {
			topHex, topOK := composite(dst.NRGBAAt(c, 2*r))
			botHex, botOK := composite(dst.NRGBAAt(c, 2*r+1))

			var ch rune
			var fg, bg string
			switch {
			case !topOK && !botOK:
				ch = ' '
				fg, bg = "-", "-"
			case topOK && !botOK:
				ch = '▀'
				fg, bg = topHex, "-"
			case !topOK && botOK:
				ch = '▄'
				fg, bg = botHex, "-"
			default:
				ch = '▀'
				fg, bg = topHex, botHex
			}

			if fg != curFG || bg != curBG {
				sb.WriteString("[" + fg + ":" + bg + "]")
				curFG, curBG = fg, bg
				styled = true
			}
			sb.WriteRune(ch)
		}
		if styled && (curFG != "-" || curBG != "-") {
			sb.WriteString("[-:-]")
		}
		lines[r] = sb.String()
	}
	return lines
}

// encodeInlinePNG scales img to crisp native-terminal pixel dimensions for a
// (cols, rows) cell box and encodes it as PNG along with its pixel dimensions.
func encodeInlinePNG(img image.Image, cols, rows int) (pngBytes []byte, imgW, imgH int, err error) {
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, 0, 0, errors.New("empty image bounds")
	}

	targetW := cols * nativeCellPixelW
	targetH := rows * nativeCellPixelH
	if targetW > maxNativePixelDim {
		targetW = maxNativePixelDim
	}
	if targetH > maxNativePixelDim {
		targetH = maxNativePixelDim
	}

	// Preserve exact image aspect ratio without upscaling beyond source size.
	scale := math.Min(float64(targetW)/float64(srcW), float64(targetH)/float64(srcH))
	if scale > 1.0 {
		scale = 1.0
	}
	outW := int(math.Round(float64(srcW) * scale))
	outH := int(math.Round(float64(srcH) * scale))
	if outW < 1 {
		outW = 1
	}
	if outH < 1 {
		outH = 1
	}

	var encoded image.Image = img
	if outW != srcW || outH != srcH {
		dst := image.NewNRGBA(image.Rect(0, 0, outW, outH))
		xdraw.BiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Over, nil)
		encoded = dst
	}

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, encoded); err != nil {
		return nil, 0, 0, fmt.Errorf("encode inline png: %w", err)
	}
	return buf.Bytes(), outW, outH, nil
}

// inlineRenderEntry holds the cached rendering for one image file at one
// (maxCols, maxRows, proto, bg) configuration.
type inlineRenderEntry struct {
	cols       int
	rows       int
	lines      []string // tview-tagged lines (half-blocks or placeholder spaces)
	pngData    []byte   // resized PNG for native graphics protocols
	pngW       int
	pngH       int
	decodedImg image.Image // scaled image kept for iTerm2 vertical cropping
	graphicsID uint32      // deterministic Kitty image ID
	failed     bool
}

type inlineCacheKey struct {
	path    string
	modNano int64
	maxCols int
	maxRows int
	proto   graphicsProtocol
	bgHex   string
}

var (
	inlineCacheMu    sync.Mutex
	inlineCache             = make(map[inlineCacheKey]*inlineRenderEntry)
	nextGraphicsID   uint32 = 1
	graphicsIDByPath        = make(map[string]uint32)
)

// clearInlineMediaCache resets the in-memory render cache (used by tests).
func clearInlineMediaCache() {
	inlineCacheMu.Lock()
	inlineCache = make(map[inlineCacheKey]*inlineRenderEntry)
	graphicsIDByPath = make(map[string]uint32)
	nextGraphicsID = 1
	inlineCacheMu.Unlock()
}

// getOrRenderInlineMedia loads (or retrieves from cache) the inline rendering
// of path constrained to (maxCols, maxRows) using proto.
func getOrRenderInlineMedia(path string, maxCols, maxRows int, proto graphicsProtocol, dirs ...string) *inlineRenderEntry {
	if proto == protoNone || path == "" || maxCols <= 0 || maxRows <= 0 {
		return nil
	}
	resolved, err := messages.ResolveFileWithin(path, dirs...)
	if err != nil {
		return nil
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}

	bgR, bgG, bgB := configuredBackgroundRGB()
	bgHex := fmt.Sprintf("#%02x%02x%02x", bgR, bgG, bgB)
	key := inlineCacheKey{
		path:    resolved,
		modNano: fi.ModTime().UnixNano(),
		maxCols: maxCols,
		maxRows: maxRows,
		proto:   proto,
		bgHex:   bgHex,
	}

	inlineCacheMu.Lock()
	if entry, ok := inlineCache[key]; ok {
		inlineCacheMu.Unlock()
		if entry.failed {
			return nil
		}
		return entry
	}
	inlineCacheMu.Unlock()

	img, err := decodeInlineImageFile(resolved, dirs...)
	if err != nil {
		cacheInlineEntry(key, &inlineRenderEntry{failed: true})
		return nil
	}

	b := img.Bounds()
	cols, rows := calcInlineCellSize(b.Dx(), b.Dy(), maxCols, maxRows)
	if cols <= 0 || rows <= 0 {
		cacheInlineEntry(key, &inlineRenderEntry{failed: true})
		return nil
	}

	entry := &inlineRenderEntry{
		cols: cols,
		rows: rows,
	}

	switch proto {
	case protoHalfBlock:
		entry.lines = renderHalfBlockLines(img, cols, rows, bgR, bgG, bgB)
	case protoKitty, protoITerm2:
		pngBytes, pw, ph, encErr := encodeInlinePNG(img, cols, rows)
		if encErr != nil {
			// Fall back cleanly to half-blocks if PNG encoding fails.
			entry.lines = renderHalfBlockLines(img, cols, rows, bgR, bgG, bgB)
		} else {
			entry.pngData = pngBytes
			entry.pngW = pw
			entry.pngH = ph
			entry.graphicsID = allocGraphicsID(resolved, pw, ph)
			// Keep scaled image for iTerm2 vertical cropping when partially scrolled.
			if proto == protoITerm2 {
				if decoded, err := png.Decode(bytes.NewReader(pngBytes)); err == nil {
					entry.decodedImg = decoded
				}
			}
			blank := strings.Repeat(" ", cols)
			entry.lines = make([]string, rows)
			for i := range entry.lines {
				entry.lines[i] = blank
			}
		}
	}

	cacheInlineEntry(key, entry)
	return entry
}

func cacheInlineEntry(key inlineCacheKey, entry *inlineRenderEntry) {
	inlineCacheMu.Lock()
	if len(inlineCache) >= maxInlineCacheEntries {
		// Evict whole map to keep cache bounded without extra bookkeeping.
		inlineCache = make(map[inlineCacheKey]*inlineRenderEntry)
	}
	inlineCache[key] = entry
	inlineCacheMu.Unlock()
}

func allocGraphicsID(resolvedPath string, w, h int) uint32 {
	idKey := fmt.Sprintf("%s|%dx%d", resolvedPath, w, h)
	inlineCacheMu.Lock()
	defer inlineCacheMu.Unlock()
	if id, ok := graphicsIDByPath[idKey]; ok {
		return id
	}
	id := nextGraphicsID
	nextGraphicsID++
	if nextGraphicsID == 0 {
		nextGraphicsID = 1
	}
	graphicsIDByPath[idKey] = id
	return id
}

// splitInlineMediaCaption extracts the user-facing caption and fallback dim
// label for an inline-rendered image or sticker message.
func splitInlineMediaCaption(msg *messages.Message) (caption, dimLabel string) {
	switch msg.MediaKind {
	case messages.MediaKindImage:
		if msg.Text == "[IMAGE]" {
			return "", "[IMAGE]"
		}
		if strings.HasPrefix(msg.Text, "[IMAGE] ") {
			return strings.TrimPrefix(msg.Text, "[IMAGE] "), ""
		}
		return msg.Text, ""
	case messages.MediaKindSticker:
		if msg.Text == "[STICKER]" {
			return "", "[STICKER]"
		}
		return msg.Text, ""
	default:
		return msg.Text, ""
	}
}
