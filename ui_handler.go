// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/PalWorks/whatscli/config"
	"github.com/PalWorks/whatscli/messages"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

type UiHandler struct{}

func (u UiHandler) NewMessage(msg messages.Message) {
	// QueueUpdateDraw must be called from a goroutine to avoid blocking the caller.
	go ctx.App.QueueUpdateDraw(func() {
		if strings.TrimSpace(msg.Text) == "" {
			return
		}
		prev := lastNonEmptyMessage(ctx.CurRegions)
		ctx.CurRegions = append(ctx.CurRegions, msg)
		if !showingChat || (isInlineMediaMessage(&msg) && activeGraphicsProtocol() != protoNone) {
			renderScreen(ctx.CurRegions)
			ctx.TextView.ScrollToEnd()
			return
		}
		w := chatViewWidth()
		grouped := sameMessageGroup(prev, &msg)
		prefix := ""
		if prev != nil && !grouped {
			prefix = "\n"
		}
		PrintText(prefix + formatMessage(&msg, w, !grouped))
	})
}

func (u UiHandler) NewScreen(msgs []messages.Message) {
	go ctx.App.QueueUpdateDraw(func() {
		renderScreen(msgs)
	})
}

// NewScreenWithStatus redraws the messages and prints errs and status after
// them in one queued draw, so the order is fixed (ROADMAP row 10).
func (u UiHandler) NewScreenWithStatus(msgs []messages.Message, status string, errs ...error) {
	go ctx.App.QueueUpdateDraw(func() {
		renderScreen(msgs)
		for _, err := range errs {
			PrintError(err)
		}
		if status != "" {
			PrintText(status)
		}
	})
}

// Message pane state (UI goroutine only).
var (
	renderedChat      string
	renderedChatWidth int
	showingChat       bool
)

// renderScreen replaces the message pane with msgs. UI goroutine only. A
// newly opened chat starts at its latest message; a redraw of the same chat
// keeps the user's scroll position (staying pinned to the bottom when already
// at the bottom, and keeping any active message highlight).
func renderScreen(msgs []messages.Message) {
	sameChat := ctx.CurrentReceiver.Id == renderedChat && showingChat
	var prevOff int
	var prevAtBottom bool
	var prevHighlights []string
	if sameChat {
		_, _, _, h := ctx.TextView.GetInnerRect()
		prevOff, _ = ctx.TextView.GetScrollOffset()
		total := ctx.TextView.GetWrappedLineCount()
		prevAtBottom = total <= h || prevOff >= total-h-1
		prevHighlights = ctx.TextView.GetHighlights()
	}

	ctx.TextView.Clear()
	w := chatViewWidth()
	renderedChatWidth = w
	screen, slots := renderMessagesLayout(msgs, w)
	renderedMediaSlots = slots
	inlineGraphics.markDirty()
	ctx.TextView.SetText(screen)
	ctx.CurRegions = msgs
	showingChat = screen != ""
	if ctx.CurrentReceiver.Id != renderedChat {
		renderedChat = ctx.CurrentReceiver.Id
		ctx.TextView.ScrollToEnd()
	} else if sameChat && showingChat {
		if len(prevHighlights) > 0 {
			ctx.TextView.Highlight(prevHighlights...)
			ctx.TextView.ScrollToHighlight()
		} else if prevAtBottom {
			ctx.TextView.ScrollToEnd()
		} else {
			ctx.TextView.ScrollTo(prevOff, 0)
		}
	}
	if screen == "" {
		if ctx.CurrentReceiver.Id == "" {
			PrintHelp()
		} else {
			PrintText("[::d] ~~~ no messages, press " + config.Config.Keymap.CommandBacklog + " to load backlog if available ~~~[::-]")
		}
	}
}

// afterDraw runs after every frame: it draws the scroll bars and, when the
// message pane width changes (for example on terminal resize), schedules a
// reflow so left/right alignment matches the new width.
func afterDraw(screen tcell.Screen) {
	drawScrollBars(screen)
	maybeReflowMessages()
}

// maybeReflowMessages schedules a single reflow when the message pane width
// changes while a chat is on screen. UI goroutine only.
func maybeReflowMessages() {
	if !showingChat || ctx.CurrentReceiver.Id == "" || len(ctx.CurRegions) == 0 {
		return
	}
	w := chatViewWidth()
	if w <= 0 || w == renderedChatWidth {
		return
	}
	renderedChatWidth = w
	go ctx.App.QueueUpdateDraw(func() {
		reflowCurrentChat()
	})
}

// reflowCurrentChat re-renders the open chat for the current pane width,
// keeping the user's scroll position and any highlighted message.
func reflowCurrentChat() {
	if !showingChat || ctx.CurrentReceiver.Id == "" || len(ctx.CurRegions) == 0 {
		return
	}
	_, _, _, h := ctx.TextView.GetInnerRect()
	off, _ := ctx.TextView.GetScrollOffset()
	total := ctx.TextView.GetWrappedLineCount()
	atBottom := total <= h || off >= total-h-1
	hls := ctx.TextView.GetHighlights()

	renderScreen(ctx.CurRegions)

	if len(hls) > 0 {
		ctx.TextView.Highlight(hls...)
		ctx.TextView.ScrollToHighlight()
	} else if atBottom {
		ctx.TextView.ScrollToEnd()
	} else {
		ctx.TextView.ScrollTo(off, 0)
	}
}

// UpdateChatList updates the table with the PriorityQueue content
func (u UiHandler) UpdateChatList(pq []*messages.Conversation) {
	go ctx.App.QueueUpdateDraw(func() {
		// Update the store
		ctx.AllChats = make([]*messages.Conversation, len(pq))
		copy(ctx.AllChats, pq)

		// Sort the full list once
		sort.Slice(ctx.AllChats, func(i, j int) bool {
			a, b := ctx.AllChats[i], ctx.AllChats[j]

			// Pinned check
			if a.IsPinned && !b.IsPinned {
				return true
			}
			if !a.IsPinned && b.IsPinned {
				return false
			}

			// Time check (descending)
			return a.LastMsgTime > b.LastMsgTime
		})

		RenderChatTable()
	})
}

// SetChats is a legacy no-op kept for UiMessageHandler interface compatibility.
func (u UiHandler) SetChats(ids []messages.Chat) {}

func (u UiHandler) PrintError(err error) {
	go ctx.App.QueueUpdateDraw(func() {
		PrintError(err)
	})
}

func (u UiHandler) PrintText(msg string) {
	go ctx.App.QueueUpdateDraw(func() {
		PrintText(msg)
	})
}

func (u UiHandler) PrintQR(qr string) {
	go ctx.App.QueueUpdateDraw(func() {
		showingChat = false
		renderedMediaSlots = nil
		inlineGraphics.markDirty()
		fmt.Fprint(tview.ANSIWriter(ctx.TextView), qr+"\n")
	})
}

// PrintFile renders an image or sticker with show_command, falling back to the
// built-in pure-Go TrueColor half-block renderer when the external viewer is
// unavailable or cannot decode the format (for example WebP stickers with jp2a).
// The viewer runs in its own goroutine under a timeout; only writing its output
// is queued on the UI goroutine, so a slow viewer never freezes input or redraws
// (ROADMAP row 6).
func (u UiHandler) PrintFile(path string) {
	general := config.Config.General
	go func() {
		out, err := renderImage(general.ShowCommand, path, imageViewerTimeout,
			general.DownloadPath, general.PreviewPath, general.InlineCachePath)
		if err != nil {
			if img, decErr := decodeInlineImageFile(path, general.DownloadPath, general.PreviewPath, general.InlineCachePath); decErr == nil {
				bgR, bgG, bgB := configuredBackgroundRGB()
				ctx.App.QueueUpdateDraw(func() {
					_, maxMsg := messageLayoutWidths(chatViewWidth())
					maxCols, maxRows := inlineMediaBounds(false, maxMsg)
					b := img.Bounds()
					cols, rows := calcInlineCellSize(b.Dx(), b.Dy(), maxCols, maxRows)
					lines := renderHalfBlockLines(img, cols, rows, bgR, bgG, bgB)
					PrintText(strings.Join(lines, "\n"))
				})
				return
			}
		}
		ctx.App.QueueUpdateDraw(func() {
			if err != nil {
				PrintError(err)
				return
			}
			_, _ = tview.ANSIWriter(ctx.TextView).Write(out)
		})
	}()
}

// OpenFile starts the system opener for path (a file or URL) without
// waiting for it. A start failure is returned; a failure reported by the
// opener when it exits is printed later.
func (u UiHandler) OpenFile(path string) error {
	return startOpener(openerCommand(path), u.PrintError)
}

func (u UiHandler) SetStatus(status messages.SessionStatus) {
	go ctx.App.QueueUpdateDraw(func() {
		UpdateStatusBar(status)
	})
}

func (u UiHandler) ShowColorList() {
	out := ""
	for idx := range tcell.ColorNames {
		out = out + "[" + idx + "]" + idx + "[-]\n"
	}
	PrintText(out)
}

func (u UiHandler) Clear() {
	go ctx.App.QueueUpdateDraw(func() {
		showingChat = false
		renderedMediaSlots = nil
		inlineGraphics.markDirty()
		ctx.TextView.Clear()
		PrintHelp()
	})
}

// ReplaceText clears the pane (for example a QR code after login) and
// prints the help and txt in one queued draw, so the order is fixed.
func (u UiHandler) ReplaceText(txt string) {
	go ctx.App.QueueUpdateDraw(func() {
		showingChat = false
		renderedMediaSlots = nil
		inlineGraphics.markDirty()
		ctx.TextView.Clear()
		PrintHelp()
		PrintText(txt)
	})
}

// PrintHelp opens the help window (the /help command).
func (u UiHandler) PrintHelp() {
	go ctx.App.QueueUpdateDraw(func() {
		showOverlay("help")
	})
}

func (u UiHandler) PrintCommands() {
	go ctx.App.QueueUpdateDraw(func() {
		PrintHelp()
	})
}

func (u UiHandler) Quit() {
	go ctx.App.QueueUpdateDraw(func() {
		ctx.App.Stop()
	})
}

func (u UiHandler) UpdateQR(qr string, attempt int, timeout int) {
	// Pre-calculate the content to ensure atomic rendering
	// Translate ANSI codes in the QR string to tview tags to avoid using ANSIWriter during draw
	qtTrans := tview.TranslateANSI(qr)

	go ctx.App.QueueUpdateDraw(func() {
		showingChat = false
		renderedMediaSlots = nil
		inlineGraphics.markDirty()
		// 1. Clear Screen
		ctx.TextView.Clear()

		// 2. Print Help
		PrintHelp()

		// 3. Construct Full Output (Header + QR)
		var output string
		if timeout > 0 {
			output = fmt.Sprintf("\n\n=== QR Code Generated (Attempt %d) - Auto-refreshing in %ds ===\n\nScan this with WhatsApp:\n\n", attempt, timeout)
		} else {
			output = fmt.Sprintf("\n\n=== QR Code Generated (Attempt %d) - Awaiting new QR code from WhatsApp Server ===\n\nScan this with WhatsApp:\n\n", attempt)
		}

		output += qtTrans + "\n"

		// 4. Atomic Write (Standard Writer)
		fmt.Fprint(ctx.TextView, output)

		// 5. Auto-scroll to QR code so it's visible without manual scrolling
		ctx.TextView.ScrollToEnd()

		// 6. Ensure input field is focused and cleared so commands can be entered
		ctx.App.SetFocus(ctx.TextInput)
	})
}
