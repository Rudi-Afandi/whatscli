// SPDX-License-Identifier: AGPL-3.0-only

package main

// ui_graphics.go: native terminal graphics overlay (Kitty Graphics Protocol for
// Kitty/Ghostty/WezTerm and OSC 1337 Inline Images for iTerm2) synchronized
// right after tcell.Screen.Show() via a thin graphicsScreen wrapper.

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"io"
	"strings"

	"github.com/gdamore/tcell/v2"
)

const kittyChunkSize = 4096

// mediaPlacementSlot records the logical location of one inline media block
// inside ctx.TextView's rendered lines.
type mediaPlacementSlot struct {
	msgID     string
	lineStart int
	colOffset int
	cols      int
	rows      int
	entry     *inlineRenderEntry
}

// visiblePlacement is the clipped on-screen rectangle of one mediaPlacementSlot.
type visiblePlacement struct {
	graphicsID uint32
	screenX    int
	screenY    int
	cols       int
	rows       int
	totalRows  int
	clipTop    int
	srcY       int
	srcH       int
	entry      *inlineRenderEntry
}

// UI-goroutine state tracking inline slots in the currently rendered chat.
var (
	renderedMediaSlots []mediaPlacementSlot
	inlineGraphics     = graphicsManager{
		transmitted: make(map[uint32]bool),
	}
)

// graphicsManager tracks placed native terminal images across frames so
// unchanged frames emit zero graphics bytes and scroll/overlay changes never
// leave stale pixels behind. UI goroutine only.
type graphicsManager struct {
	transmitted    map[uint32]bool
	lastVisible    []visiblePlacement
	lastProto      graphicsProtocol
	lastHighlights string
	forceRedraw    bool
}

// markDirty forces the next Show() to clear and re-place active images.
func (m *graphicsManager) markDirty() {
	m.forceRedraw = true
}

// computeVisiblePlacements projects slots into screen coordinates using the
// TextView inner rectangle and scroll offsets, clipping images that extend
// past the top or bottom of the viewport.
func computeVisiblePlacements(slots []mediaPlacementSlot, viewX, viewY, viewW, viewH, scrollRow, scrollCol int) []visiblePlacement {
	if len(slots) == 0 || viewW <= 0 || viewH <= 0 {
		return nil
	}
	var out []visiblePlacement
	viewBottom := scrollRow + viewH
	for _, s := range slots {
		if s.entry == nil || len(s.entry.pngData) == 0 || s.cols <= 0 || s.rows <= 0 {
			continue
		}
		slotTop := s.lineStart
		slotBottom := s.lineStart + s.rows
		if slotBottom <= scrollRow || slotTop >= viewBottom {
			continue
		}
		col := s.colOffset - scrollCol
		if col < 0 || col+s.cols > viewW {
			continue
		}

		visTop := slotTop
		if visTop < scrollRow {
			visTop = scrollRow
		}
		visBottom := slotBottom
		if visBottom > viewBottom {
			visBottom = viewBottom
		}
		visRows := visBottom - visTop
		if visRows <= 0 {
			continue
		}
		clipTop := visTop - slotTop

		srcY := 0
		srcH := s.entry.pngH
		if visRows < s.rows && s.entry.pngH > 0 {
			srcY = clipTop * s.entry.pngH / s.rows
			srcH = visRows * s.entry.pngH / s.rows
			if srcY >= s.entry.pngH {
				continue
			}
			if srcH < 1 {
				srcH = 1
			}
			if srcY+srcH > s.entry.pngH {
				srcH = s.entry.pngH - srcY
			}
		}

		out = append(out, visiblePlacement{
			graphicsID: s.entry.graphicsID,
			screenX:    viewX + col,
			screenY:    viewY + (visTop - scrollRow),
			cols:       s.cols,
			rows:       visRows,
			totalRows:  s.rows,
			clipTop:    clipTop,
			srcY:       srcY,
			srcH:       srcH,
			entry:      s.entry,
		})
	}
	return out
}

func placementsEqual(a, b []visiblePlacement) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].graphicsID != b[i].graphicsID ||
			a[i].screenX != b[i].screenX ||
			a[i].screenY != b[i].screenY ||
			a[i].cols != b[i].cols ||
			a[i].rows != b[i].rows ||
			a[i].srcY != b[i].srcY ||
			a[i].srcH != b[i].srcH {
			return false
		}
	}
	return true
}

// flush synchronizes native terminal graphics to w immediately after tcell has
// flushed screen cells.
func (m *graphicsManager) flush(screen tcell.Screen, w io.Writer) {
	if w == nil || ctx == nil || ctx.TextView == nil {
		return
	}

	proto := activeGraphicsProtocol()
	var want []visiblePlacement
	highlights := ""

	if (proto == protoKitty || proto == protoITerm2) &&
		showingChat && !overlayOpen() && !commandListOpen() && len(renderedMediaSlots) > 0 {
		vx, vy, vw, vh := ctx.TextView.GetInnerRect()
		scrollRow, scrollCol := ctx.TextView.GetScrollOffset()
		want = computeVisiblePlacements(renderedMediaSlots, vx, vy, vw, vh, scrollRow, scrollCol)
		highlights = strings.Join(ctx.TextView.GetHighlights(), ",")
	}

	if !m.forceRedraw && m.lastProto == proto && m.lastHighlights == highlights && placementsEqual(m.lastVisible, want) {
		return
	}

	var buf bytes.Buffer
	needClearKitty := (m.lastProto == protoKitty && len(m.lastVisible) > 0) ||
		(proto == protoKitty && (len(m.lastVisible) > 0 || m.forceRedraw))

	if needClearKitty || len(want) > 0 || (m.lastProto == protoITerm2 && len(m.lastVisible) > 0) {
		// Save cursor position so TextInput's cursor stays intact.
		buf.WriteString("\x1b7")

		if needClearKitty {
			writeKittyClearPlacements(&buf)
		}

		if m.lastProto == protoITerm2 && len(m.lastVisible) > 0 {
			eraseUncoveredITerm2Cells(&buf, screen, m.lastVisible, want)
		}

		switch proto {
		case protoKitty:
			if m.transmitted == nil {
				m.transmitted = make(map[uint32]bool)
			}
			for i, p := range want {
				if !m.transmitted[p.graphicsID] {
					writeKittyTransmit(&buf, p.graphicsID, p.entry.pngData)
					m.transmitted[p.graphicsID] = true
				}
				writeKittyPlace(&buf, p, uint32(i+1))
			}
		case protoITerm2:
			for _, p := range want {
				writeITerm2Place(&buf, p)
			}
		}

		buf.WriteString("\x1b8")
		_, _ = w.Write(buf.Bytes())
	}

	m.lastVisible = want
	m.lastProto = proto
	m.lastHighlights = highlights
	m.forceRedraw = false
}

// cleanup frees all transmitted images in the terminal on application exit.
func (m *graphicsManager) cleanup(w io.Writer) {
	if w == nil {
		return
	}
	if m.lastProto == protoKitty || len(m.transmitted) > 0 {
		var buf bytes.Buffer
		writeKittyDeleteAll(&buf)
		_, _ = w.Write(buf.Bytes())
		m.transmitted = make(map[uint32]bool)
	}
	m.lastVisible = nil
}

// writeKittyClearPlacements deletes visible image placements while keeping
// transmitted image payloads cached in terminal memory.
func writeKittyClearPlacements(buf *bytes.Buffer) {
	buf.WriteString("\x1b_Ga=d,d=a,q=2\x1b\\")
}

// writeKittyDeleteAll deletes visible placements and frees terminal image data.
func writeKittyDeleteAll(buf *bytes.Buffer) {
	buf.WriteString("\x1b_Ga=d,d=A,q=2\x1b\\")
}

// writeKittyTransmit uploads pngData under image ID id using chunked base64.
// Always sets q=2 (quiet) so the terminal never sends reply sequences to stdin.
func writeKittyTransmit(buf *bytes.Buffer, id uint32, pngData []byte) {
	if len(pngData) == 0 {
		return
	}
	encoded := base64.StdEncoding.EncodeToString(pngData)
	for offset := 0; offset < len(encoded); offset += kittyChunkSize {
		end := offset + kittyChunkSize
		more := 1
		if end >= len(encoded) {
			end = len(encoded)
			more = 0
		}
		chunk := encoded[offset:end]
		if offset == 0 {
			fmt.Fprintf(buf, "\x1b_Ga=t,f=100,t=d,i=%d,q=2,m=%d;%s\x1b\\", id, more, chunk)
		} else {
			fmt.Fprintf(buf, "\x1b_Gm=%d,q=2;%s\x1b\\", more, chunk)
		}
	}
}

// writeKittyPlace positions the cursor at p's top-left cell and places image
// id, cropping the source vertically when the image is partially scrolled.
func writeKittyPlace(buf *bytes.Buffer, p visiblePlacement, placementID uint32) {
	fmt.Fprintf(buf, "\x1b[%d;%dH", p.screenY+1, p.screenX+1)
	if p.rows == p.totalRows && p.clipTop == 0 {
		fmt.Fprintf(buf, "\x1b_Ga=p,i=%d,p=%d,c=%d,r=%d,C=1,q=2\x1b\\",
			p.graphicsID, placementID, p.cols, p.rows)
		return
	}
	fmt.Fprintf(buf, "\x1b_Ga=p,i=%d,p=%d,c=%d,r=%d,x=0,y=%d,w=%d,h=%d,C=1,q=2\x1b\\",
		p.graphicsID, placementID, p.cols, p.rows, p.srcY, p.entry.pngW, p.srcH)
}

// writeITerm2Place draws p using the iTerm2 Inline Images Protocol (OSC 1337),
// cropping the PNG vertically when partially scrolled.
func writeITerm2Place(buf *bytes.Buffer, p visiblePlacement) {
	pngData := p.entry.pngData
	if p.rows < p.totalRows && p.entry.decodedImg != nil {
		if cropped, err := cropImageVerticalPNG(p.entry.decodedImg, p.srcY, p.srcH); err == nil {
			pngData = cropped
		}
	}
	if len(pngData) == 0 {
		return
	}
	encoded := base64.StdEncoding.EncodeToString(pngData)
	fmt.Fprintf(buf, "\x1b[%d;%dH", p.screenY+1, p.screenX+1)
	fmt.Fprintf(buf, "\x1b]1337;File=inline=1;size=%d;width=%d;height=%d;preserveAspectRatio=0:%s\a",
		len(pngData), p.cols, p.rows, encoded)
}

// cropImageVerticalPNG crops src to the vertical band [y, y+h) and encodes PNG.
func cropImageVerticalPNG(src image.Image, y, h int) ([]byte, error) {
	b := src.Bounds()
	y0 := b.Min.Y + y
	y1 := y0 + h
	if y0 < b.Min.Y {
		y0 = b.Min.Y
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	if y1 <= y0 {
		return nil, fmt.Errorf("empty crop band %d..%d", y0, y1)
	}
	rect := image.Rect(b.Min.X, y0, b.Max.X, y1)
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	var cropped image.Image
	if si, ok := src.(subImager); ok {
		cropped = si.SubImage(rect)
	} else {
		dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), y1-y0))
		for row := y0; row < y1; row++ {
			for col := b.Min.X; col < b.Max.X; col++ {
				dst.Set(col-b.Min.X, row-y0, src.At(col, row))
			}
		}
		cropped = dst
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, cropped); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// eraseUncoveredITerm2Cells writes plain spaces over cells that previously
// held an iTerm2 image and are currently blank in screen (tcell won't re-emit
// unchanged blank spaces on its own).
func eraseUncoveredITerm2Cells(buf *bytes.Buffer, screen tcell.Screen, prev, next []visiblePlacement) {
	if screen == nil {
		return
	}
	covered := func(x, y int) bool {
		for _, n := range next {
			if x >= n.screenX && x < n.screenX+n.cols && y >= n.screenY && y < n.screenY+n.rows {
				return true
			}
		}
		return false
	}
	for _, p := range prev {
		for row := p.screenY; row < p.screenY+p.rows; row++ {
			for col := p.screenX; col < p.screenX+p.cols; col++ {
				if covered(col, row) {
					continue
				}
				str, _, _ := screen.Get(col, row)
				if str == "" || str == " " {
					fmt.Fprintf(buf, "\x1b[%d;%dH ", row+1, col+1)
				}
			}
		}
	}
}

// graphicsScreen wraps tcell.Screen so native terminal graphics are flushed
// immediately after tcell writes cell updates to the TTY.
type graphicsScreen struct {
	tcell.Screen
	mgr *graphicsManager
}

func newGraphicsScreen(s tcell.Screen, mgr *graphicsManager) *graphicsScreen {
	return &graphicsScreen{Screen: s, mgr: mgr}
}

func (g *graphicsScreen) ttyWriter() io.Writer {
	if tty, ok := g.Screen.Tty(); ok && tty != nil {
		return tty
	}
	return nil
}

func (g *graphicsScreen) Show() {
	g.Screen.Show()
	if g.mgr != nil {
		g.mgr.flush(g.Screen, g.ttyWriter())
	}
}

func (g *graphicsScreen) Sync() {
	g.Screen.Sync()
	if g.mgr != nil {
		g.mgr.markDirty()
		g.mgr.flush(g.Screen, g.ttyWriter())
	}
}

func (g *graphicsScreen) Fini() {
	if g.mgr != nil {
		g.mgr.cleanup(g.ttyWriter())
	}
	g.Screen.Fini()
}
