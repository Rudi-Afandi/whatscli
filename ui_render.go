// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/PalWorks/whatscli/config"
	"github.com/PalWorks/whatscli/messages"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// messageTimeFormat is the compact timestamp shown on each message header.
const messageTimeFormat = "02/01 15:04"

// chatViewWidth returns the inner width of the message pane, or 0 when the UI
// has not been initialized or laid out yet.
func chatViewWidth() int {
	if ctx == nil || ctx.TextView == nil {
		return 0
	}
	_, _, w, _ := ctx.TextView.GetInnerRect()
	return w
}

// messageLayoutWidths computes the usable right-edge width and maximum message
// width for a message pane of paneWidth columns. Leaving one column on the
// right keeps right-aligned text clear of the border and scroll bar, and
// capping messages at 70% of the pane creates clear left/right separation.
func messageLayoutWidths(paneWidth int) (usable, maxMsg int) {
	if paneWidth <= 0 {
		return 0, 0
	}
	usable = paneWidth - 1
	if usable < 20 {
		usable = paneWidth
		return usable, usable
	}
	maxMsg = usable * 70 / 100
	if maxMsg < 24 {
		maxMsg = 24
	}
	if maxMsg > usable {
		maxMsg = usable
	}
	return usable, maxMsg
}

// wrapMessageBody escapes tview tags in rawText and wraps each paragraph to
// maxWidth screen columns. Tabs are expanded to four spaces so visual widths
// stay consistent regardless of horizontal padding.
func wrapMessageBody(rawText string, maxWidth int) []string {
	normalized := strings.ReplaceAll(rawText, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\t", "    ")
	paras := strings.Split(normalized, "\n")
	if maxWidth <= 0 {
		lines := make([]string, len(paras))
		for i, p := range paras {
			lines[i] = tview.Escape(p)
		}
		return lines
	}
	var lines []string
	for _, p := range paras {
		if p == "" {
			lines = append(lines, "")
			continue
		}
		escaped := tview.Escape(p)
		wrapped := tview.WordWrap(escaped, maxWidth)
		if len(wrapped) == 0 {
			lines = append(lines, "")
			continue
		}
		for _, w := range wrapped {
			lines = append(lines, strings.TrimRight(w, " "))
		}
	}
	return lines
}

// sameMessageGroup reports whether cur should be grouped under prev's header:
// same sender (both FromMe, or same contact) within the same local calendar
// minute.
func sameMessageGroup(prev, cur *messages.Message) bool {
	if prev == nil || cur == nil {
		return false
	}
	if prev.FromMe != cur.FromMe {
		return false
	}
	if !prev.FromMe {
		if prev.ContactId != "" && cur.ContactId != "" {
			if prev.ContactId != cur.ContactId {
				return false
			}
		}
		if prev.ContactShort != cur.ContactShort {
			return false
		}
	}
	pt := time.Unix(int64(prev.Timestamp), 0)
	ct := time.Unix(int64(cur.Timestamp), 0)
	return pt.Year() == ct.Year() &&
		pt.Month() == ct.Month() &&
		pt.Day() == ct.Day() &&
		pt.Hour() == ct.Hour() &&
		pt.Minute() == ct.Minute()
}

// lastNonEmptyMessage returns a pointer to the last message in msgs with
// non-whitespace text, or nil if none exists.
func lastNonEmptyMessage(msgs []messages.Message) *messages.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if strings.TrimSpace(msgs[i].Text) != "" {
			return &msgs[i]
		}
	}
	return nil
}

// get a string representation of all messages for chat
func getMessagesString(msgs []messages.Message, paneWidth int) string {
	text, _ := renderMessagesLayout(msgs, paneWidth)
	return text
}

// renderMessagesLayout renders msgs into a tview-tagged string and returns the
// exact line/column placement slots for any native-graphics inline media.
func renderMessagesLayout(msgs []messages.Message, paneWidth int) (string, []mediaPlacementSlot) {
	var out strings.Builder
	var slots []mediaPlacementSlot
	var prev *messages.Message
	curLine := 0
	for i := range msgs {
		msg := &msgs[i]
		if strings.TrimSpace(msg.Text) == "" {
			continue // skip empty/protocol messages
		}
		grouped := sameMessageGroup(prev, msg)
		if prev != nil && !grouped {
			out.WriteByte('\n')
			curLine++
		}
		formatted, slot, lineCount := formatMessageLayout(msg, paneWidth, !grouped, curLine)
		out.WriteString(formatted)
		out.WriteByte('\n')
		if slot != nil {
			slots = append(slots, *slot)
		}
		curLine += lineCount
		prev = msg
	}
	return out.String(), slots
}

// getTextMessageString formats a single standalone message with its header.
func getTextMessageString(msg *messages.Message, paneWidth int) string {
	return formatMessage(msg, paneWidth, true)
}

// formatMessage creates a formatted string with tview region tags for msg.Id.
// Contact messages align on the left and own messages (FromMe) align on the
// right within paneWidth columns. When showHeader is false, the timestamp and
// sender line is omitted so consecutive messages from the same sender in the
// same minute appear stacked under one header.
func formatMessage(msg *messages.Message, paneWidth int, showHeader bool) string {
	text, _, _ := formatMessageLayout(msg, paneWidth, showHeader, 0)
	return text
}

// formatMessageLayout formats one message starting at 0-based line startLine
// and returns the formatted string, an optional native-graphics placement slot,
// and the number of lines emitted.
func formatMessageLayout(msg *messages.Message, paneWidth int, showHeader bool, startLine int) (string, *mediaPlacementSlot, int) {
	colorMe := config.Config.Colors.ChatMe
	colorContact := config.Config.Colors.ChatContact
	colorFwd := config.Config.Colors.ForwardedText

	ts := time.Unix(int64(msg.Timestamp), 0).Format(messageTimeFormat)
	usable, maxMsg := messageLayoutWidths(paneWidth)

	formatBodyLine := func(line string) string {
		if msg.Forwarded && line != "" {
			return "[" + colorFwd + "]" + line + "[-]"
		}
		return line
	}

	var mediaEntry *inlineRenderEntry
	if isInlineMediaMessage(msg) {
		if proto := activeGraphicsProtocol(); proto != protoNone {
			maxCols, maxRows := inlineMediaBounds(msg.MediaKind == messages.MediaKindSticker, maxMsg)
			mediaEntry = getOrRenderInlineMedia(msg.LocalPath, maxCols, maxRows, proto,
				config.Config.General.DownloadPath, config.Config.General.PreviewPath, config.Config.General.InlineCachePath)
		}
	}

	if mediaEntry != nil {
		return formatInlineMediaMessage(msg, mediaEntry, ts, usable, maxMsg, showHeader, startLine, colorMe, colorContact, formatBodyLine)
	}

	lines := wrapMessageBody(msg.Text, maxMsg)

	if !msg.FromMe || usable <= 0 {
		senderColor := colorContact
		sender := tview.Escape(msg.ContactShort)
		if msg.FromMe {
			senderColor = colorMe
			sender = "Me"
		}
		var out strings.Builder
		out.WriteString(`["` + msg.Id + `"]`)
		if showHeader {
			out.WriteString("[-::d]" + ts + " [" + senderColor + "::b]" + sender + ":[-::-]")
		}
		for i, line := range lines {
			if showHeader || i > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(formatBodyLine(line))
		}
		out.WriteString(`[""]`)
		s := out.String()
		return s, nil, strings.Count(s, "\n") + 1
	}

	// Outgoing message: header flush right, body left-aligned inside a
	// right-positioned block. Leading spaces stay outside the region tag so
	// message highlighting marks only the message itself.
	blockW := 0
	for _, line := range lines {
		if w := tview.TaggedStringWidth(line); w > blockW {
			blockW = w
		}
	}
	bodyPad := usable - blockW
	if bodyPad < 0 {
		bodyPad = 0
	}
	padStr := strings.Repeat(" ", bodyPad)

	var out strings.Builder
	if showHeader {
		header := "[-::d]" + ts + " [" + colorMe + "::b]Me:[-::-]"
		headerPad := usable - tview.TaggedStringWidth(header)
		if headerPad < 0 {
			headerPad = 0
		}
		out.WriteString(strings.Repeat(" ", headerPad))
		out.WriteString(`["` + msg.Id + `"]` + header + `[""]`)
	}
	for i, line := range lines {
		if showHeader || i > 0 {
			out.WriteByte('\n')
		}
		if line == "" {
			continue
		}
		out.WriteString(padStr)
		out.WriteString(`["` + msg.Id + `"]` + formatBodyLine(line) + `[""]`)
	}
	s := out.String()
	return s, nil, strings.Count(s, "\n") + 1
}

// formatInlineMediaMessage renders an image or sticker inline (half-block rows
// or reserved native-graphics cells) followed by its caption or a dim tag line.
func formatInlineMediaMessage(
	msg *messages.Message,
	entry *inlineRenderEntry,
	ts string,
	usable, maxMsg int,
	showHeader bool,
	startLine int,
	colorMe, colorContact string,
	formatBodyLine func(string) string,
) (string, *mediaPlacementSlot, int) {
	caption, dimLabel := splitInlineMediaCaption(msg)
	var tailLines []string
	if caption != "" {
		for _, l := range wrapMessageBody(caption, maxMsg) {
			tailLines = append(tailLines, formatBodyLine(l))
		}
	} else if dimLabel != "" {
		tailLines = []string{"[::d]" + tview.Escape(dimLabel) + "[::-]"}
	}

	mediaLineStart := startLine
	if showHeader {
		mediaLineStart = startLine + 1
	}

	var slot *mediaPlacementSlot
	buildSlot := func(colOffset int) *mediaPlacementSlot {
		if len(entry.pngData) == 0 {
			return nil
		}
		return &mediaPlacementSlot{
			msgID:     msg.Id,
			lineStart: mediaLineStart,
			colOffset: colOffset,
			cols:      entry.cols,
			rows:      entry.rows,
			entry:     entry,
		}
	}

	if !msg.FromMe || usable <= 0 {
		senderColor := colorContact
		sender := tview.Escape(msg.ContactShort)
		if msg.FromMe {
			senderColor = colorMe
			sender = "Me"
		}
		var out strings.Builder
		out.WriteString(`["` + msg.Id + `"]`)
		if showHeader {
			out.WriteString("[-::d]" + ts + " [" + senderColor + "::b]" + sender + ":[-::-]")
		}
		for i, line := range entry.lines {
			if showHeader || i > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(line)
		}
		for _, line := range tailLines {
			out.WriteByte('\n')
			out.WriteString(line)
		}
		out.WriteString(`[""]`)
		s := out.String()
		if usable > 0 {
			slot = buildSlot(0)
		}
		return s, slot, strings.Count(s, "\n") + 1
	}

	blockW := entry.cols
	for _, line := range tailLines {
		if w := tview.TaggedStringWidth(line); w > blockW {
			blockW = w
		}
	}
	bodyPad := usable - blockW
	if bodyPad < 0 {
		bodyPad = 0
	}
	padStr := strings.Repeat(" ", bodyPad)

	var out strings.Builder
	if showHeader {
		header := "[-::d]" + ts + " [" + colorMe + "::b]Me:[-::-]"
		headerPad := usable - tview.TaggedStringWidth(header)
		if headerPad < 0 {
			headerPad = 0
		}
		out.WriteString(strings.Repeat(" ", headerPad))
		out.WriteString(`["` + msg.Id + `"]` + header + `[""]`)
	}
	for i, line := range entry.lines {
		if showHeader || i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(padStr)
		out.WriteString(`["` + msg.Id + `"]` + line + `[""]`)
	}
	for _, line := range tailLines {
		out.WriteByte('\n')
		if line == "" {
			continue
		}
		out.WriteString(padStr)
		out.WriteString(`["` + msg.Id + `"]` + line + `[""]`)
	}
	s := out.String()
	slot = buildSlot(bodyPad)
	return s, slot, strings.Count(s, "\n") + 1
}

// formatRelativeTime formats a Unix timestamp into a WhatsApp Web–style
// relative label: "just now", "5m", "2h", "Yesterday", weekday, or "Jan 02".
func formatRelativeTime(timestamp int64) string {
	if timestamp <= 0 {
		return ""
	}
	now := time.Now()
	t := time.Unix(timestamp, 0)
	diff := now.Sub(t)

	// Guard against future timestamps (clock skew / server-side drift)
	if diff < 0 {
		return "just now"
	}

	switch {
	case diff < time.Minute:
		return "just now"
	case diff < time.Hour:
		return fmt.Sprintf("%dm", int(diff.Minutes()))
	case diff < 24*time.Hour:
		// Same calendar day check
		yN, mN, dN := now.Date()
		yT, mT, dT := t.Date()
		if yN == yT && mN == mT && dN == dT {
			return fmt.Sprintf("%dh", int(diff.Hours()))
		}
		return "Yesterday"
	case diff < 48*time.Hour:
		return "Yesterday"
	case diff < 7*24*time.Hour:
		return t.Weekday().String()[:3] // "Mon", "Tue", etc.
	default:
		// Same year → "Jan 02"; an earlier year → "Jan '06" (short, so
		// chat names keep more room in the list)
		if t.Year() == now.Year() {
			return t.Format("Jan 02")
		}
		return t.Format("Jan '06")
	}
}

// chatTimeText is the right-hand cell of a chat list row: the unread count,
// if any, then the time of the last message.
func chatTimeText(conv *messages.Conversation) string {
	ts := formatRelativeTime(conv.LastMsgTime)
	if conv.Unread == 0 {
		return ts
	}
	unread := "([" + config.Config.Colors.UnreadCount + "]" + fmt.Sprint(conv.Unread) + "[-])"
	if ts == "" {
		return unread
	}
	return unread + " " + ts
}

// RenderChatTable renders the status, chat and group tables from ctx.AllChats
func RenderChatTable() {
	// Snapshot current selection by JID
	var selectedStatusJID string
	var selectedChatJID string
	var selectedGroupJID string

	if rowS, _ := ctx.StatusTable.GetSelection(); rowS >= 0 && rowS < ctx.StatusTable.GetRowCount() {
		if cell := ctx.StatusTable.GetCell(rowS, 0); cell != nil {
			if ref := cell.GetReference(); ref != nil {
				selectedStatusJID = ref.(*messages.Conversation).JID
			}
		}
	}
	if rowC, _ := ctx.ChatTable.GetSelection(); rowC >= 0 && rowC < ctx.ChatTable.GetRowCount() {
		if cell := ctx.ChatTable.GetCell(rowC, 0); cell != nil {
			if ref := cell.GetReference(); ref != nil {
				selectedChatJID = ref.(*messages.Conversation).JID
			}
		}
	}
	if rowG, _ := ctx.GroupTable.GetSelection(); rowG >= 0 && rowG < ctx.GroupTable.GetRowCount() {
		if cell := ctx.GroupTable.GetCell(rowG, 0); cell != nil {
			if ref := cell.GetReference(); ref != nil {
				selectedGroupJID = ref.(*messages.Conversation).JID
			}
		}
	}

	displayList := ctx.AllChats

	// The time column (with the unread count) must stay visible, so names
	// are cut to the width left over by the widest time cell.
	tsWidth := 0
	for _, conv := range displayList {
		if w := tview.TaggedStringWidth(chatTimeText(conv)); w > tsWidth {
			tsWidth = w
		}
	}
	// Sidebar width minus the grid and table borders, the time and a space.
	nameWidth := config.Config.Ui.ChatSidebarWidth - 4 - tsWidth - 1
	if nameWidth < 8 {
		nameWidth = 8
	}

	// Keep each list where the user scrolled it. Setting the offset also
	// stops tview from following the end of a table that was empty when it
	// was first drawn, which showed the oldest chats at startup.
	offS, _ := ctx.StatusTable.GetOffset()
	offC, _ := ctx.ChatTable.GetOffset()
	offG, _ := ctx.GroupTable.GetOffset()
	defer func() {
		ctx.StatusTable.SetOffset(offS, 0)
		ctx.ChatTable.SetOffset(offC, 0)
		ctx.GroupTable.SetOffset(offG, 0)
	}()

	ctx.StatusTable.Clear()
	ctx.ChatTable.Clear()
	ctx.GroupTable.Clear()

	sIdx := 0
	cIdx := 0
	gIdx := 0

	// Indexes to restore
	newRowS := 0
	newRowC := 0
	newRowG := 0

	for _, conv := range displayList {
		// Skip archived chats
		if conv.IsArchived {
			continue
		}

		// Name cell
		name := conv.Name
		if name == "" {
			name = conv.JID // Fallback
		}

		// Pinned indicator
		if conv.IsPinned {
			name = "📌 " + name
		}

		cell := tview.NewTableCell(name).
			SetReference(conv).
			SetExpansion(1).
			SetMaxWidth(nameWidth).
			SetSelectable(true)

		// Time cell (right-aligned, dim) with the unread count in front
		tsCell := tview.NewTableCell(chatTimeText(conv)).
			SetAlign(tview.AlignRight).
			SetSelectable(true).
			SetExpansion(0)

		// Color & Split
		if conv.JID == messages.STATUSSUFFIX {
			// Status
			cell.SetTextColor(tcell.ColorYellow) // Distinct color
			tsCell.SetTextColor(tcell.ColorDimGray)
			ctx.StatusTable.SetCell(sIdx, 0, cell)
			ctx.StatusTable.SetCell(sIdx, 1, tsCell)
			if conv.JID == selectedStatusJID {
				newRowS = sIdx
			}
			sIdx++
		} else if strings.HasSuffix(conv.JID, messages.GROUPSUFFIX) {
			// Group
			cell.SetTextColor(tcell.ColorNames[config.Config.Colors.ListGroup])
			tsCell.SetTextColor(tcell.ColorDimGray)
			ctx.GroupTable.SetCell(gIdx, 0, cell)
			ctx.GroupTable.SetCell(gIdx, 1, tsCell)
			if conv.JID == selectedGroupJID {
				newRowG = gIdx
			}
			gIdx++
		} else {
			// Contact
			cell.SetTextColor(tcell.ColorNames[config.Config.Colors.ListContact])
			tsCell.SetTextColor(tcell.ColorDimGray)
			ctx.ChatTable.SetCell(cIdx, 0, cell)
			ctx.ChatTable.SetCell(cIdx, 1, tsCell)
			if conv.JID == selectedChatJID {
				newRowC = cIdx
			}
			cIdx++
		}
	}

	// Restore selection — guard prevents SetSelectionChangedFunc from
	// firing SetDisplayedChat during this programmatic Select().
	ctx.RenderingList = true
	if ctx.StatusTable.GetRowCount() > 0 {
		ctx.StatusTable.Select(newRowS, 0)
	}

	if ctx.ChatTable.GetRowCount() > 0 {
		ctx.ChatTable.Select(newRowC, 0)
	}

	if ctx.GroupTable.GetRowCount() > 0 {
		ctx.GroupTable.Select(newRowG, 0)
	}
	ctx.RenderingList = false
}

// imageViewerTimeout bounds one run of show_command, so a hung viewer is
// killed instead of leaving the image request pending forever.
const imageViewerTimeout = 15 * time.Second

// renderImage runs the image viewer showCommand on path and returns what it
// writes to standard output (ANSI text). It blocks until the viewer exits or
// timeout passes, so it must run off the UI goroutine (ROADMAP row 6); the
// process is always waited for, so no zombie is left.
//
// Only files strictly inside one of dirs (the configured download and
// preview directories) are shown. Both sides are symlink-resolved and
// containment is checked with filepath.Rel (audit S-2, REVIEW-3 finding 4).
func renderImage(showCommand, path string, timeout time.Duration, dirs ...string) ([]byte, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("file not found: %v", err)
	}
	resolvedPath, err := messages.ResolveFileWithin(path, dirs...)
	if err != nil {
		return nil, err
	}

	cmdParts := strings.Fields(showCommand)
	if len(cmdParts) == 0 {
		return nil, errors.New("show_command is not configured")
	}
	cmdParts = append(cmdParts, resolvedPath)

	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, cmdParts[0], cmdParts[1:]...)
	// If the viewer leaves a child holding stdout open, stop waiting for it
	// shortly after the viewer itself was killed.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if runCtx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("image viewer %s timed out after %s", cmdParts[0], timeout)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			msg := strings.TrimSpace(string(exitErr.Stderr))
			if len(msg) > 200 {
				msg = msg[:200] + "..."
			}
			return nil, fmt.Errorf("image viewer %s: %w: %s", cmdParts[0], err, msg)
		}
		return nil, fmt.Errorf("image viewer %s: %w", cmdParts[0], err)
	}
	return out, nil
}
