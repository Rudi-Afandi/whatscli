// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PalWorks/whatscli/messages"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// minimalPNG is a valid 1x1 transparent PNG.
var minimalPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestParseTaggedClipboardOutput_PNG(t *testing.T) {
	raw := "image/png\n" + base64.StdEncoding.EncodeToString(minimalPNG) + "\n"
	img, err := parseTaggedClipboardOutput(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if img.MIME != "image/png" {
		t.Errorf("MIME = %q, want image/png", img.MIME)
	}
	if len(img.Data) != len(minimalPNG) {
		t.Errorf("len(Data) = %d, want %d", len(img.Data), len(minimalPNG))
	}
}

func TestParseTaggedClipboardOutput_FileImageAndNonImage(t *testing.T) {
	dir := t.TempDir()
	pngPath := filepath.Join(dir, "clip.png")
	if err := os.WriteFile(pngPath, minimalPNG, 0600); err != nil {
		t.Fatal(err)
	}
	txtPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	fakePNGPath := filepath.Join(dir, "fake.png")
	if err := os.WriteFile(fakePNGPath, []byte("not really a png"), 0600); err != nil {
		t.Fatal(err)
	}

	img, err := parseTaggedClipboardOutput("file\n" + pngPath + "\n")
	if err != nil {
		t.Fatalf("valid image file failed: %v", err)
	}
	if img.MIME != "image/png" || img.Name != "clip.png" || len(img.Data) != len(minimalPNG) {
		t.Errorf("unexpected image result: MIME=%q Name=%q len=%d", img.MIME, img.Name, len(img.Data))
	}

	if _, err := parseTaggedClipboardOutput("file\n" + txtPath); !errors.Is(err, errNoClipboardImage) {
		t.Errorf("non-image file should return errNoClipboardImage, got %v", err)
	}
	if _, err := parseTaggedClipboardOutput("file\n" + fakePNGPath); !errors.Is(err, errNoClipboardImage) {
		t.Errorf("text file with .png extension should return errNoClipboardImage, got %v", err)
	}
	if _, err := parseTaggedClipboardOutput(""); !errors.Is(err, errNoClipboardImage) {
		t.Errorf("empty output should return errNoClipboardImage, got %v", err)
	}
}

func TestParseURIListFirstFile(t *testing.T) {
	raw := "# comment\nfile:///tmp/my%20photo.png\nfile:///tmp/second.jpg\n"
	got, ok := parseURIListFirstFile(raw)
	if !ok || got != "/tmp/my photo.png" {
		t.Errorf("parseURIListFirstFile() = (%q, %v), want (/tmp/my photo.png, true)", got, ok)
	}
	if _, ok := parseURIListFirstFile("https://example.com/a.png\n"); ok {
		t.Error("expected non-file URI to be ignored")
	}
}

func TestFormatByteSizeAndPendingLabel(t *testing.T) {
	if got := formatByteSize(512); got != "512 B" {
		t.Errorf("512 -> %q", got)
	}
	if got := formatByteSize(145408); got != "142 KB" {
		t.Errorf("145408 -> %q", got)
	}
	if got := formatByteSize(2 * 1024 * 1024); got != "2.0 MB" {
		t.Errorf("2MB -> %q", got)
	}
	lbl := pendingImageLabel(clipboardImage{Data: minimalPNG, MIME: "image/png"})
	if !strings.Contains(lbl, "Image 67 B") || !strings.Contains(lbl, "Enter: send") {
		t.Errorf("unexpected label: %q", lbl)
	}
}

func TestPendingImageStageCancelAndEnter(t *testing.T) {
	origCtx := ctx
	defer func() { ctx = origCtx }()

	tv := tview.NewTextView().SetDynamicColors(true).SetRegions(true)
	in := tview.NewInputField()
	ctx = &AppContext{
		App:       tview.NewApplication(),
		TextView:  tv,
		TextInput: in,
	}

	// Stage image
	stageClipboardImage(clipboardImage{Data: minimalPNG, MIME: "image/png"})
	if len(ctx.PendingImage) != len(minimalPNG) {
		t.Fatalf("expected staged image bytes, got %d", len(ctx.PendingImage))
	}
	if in.GetLabel() == "" {
		t.Error("expected input label to show staged image badge")
	}

	// Pressing Enter without an open chat keeps the staged image
	EnterCommand(tcell.KeyEnter)
	if len(ctx.PendingImage) != len(minimalPNG) {
		t.Error("expected staged image to stay when no receiver is selected")
	}
	if !strings.Contains(tv.GetText(true), "no receiver") {
		t.Errorf("expected 'no receiver' message, got %q", tv.GetText(true))
	}

	// Pressing Esc clears the staged image and input text
	in.SetText("my caption")
	EnterCommand(tcell.KeyEsc)
	if len(ctx.PendingImage) != 0 {
		t.Error("expected Esc to clear PendingImage")
	}
	if in.GetLabel() != "" || in.GetText() != "" {
		t.Errorf("expected Esc to clear label and text, got label=%q text=%q", in.GetLabel(), in.GetText())
	}

	// Verify Enter with an open chat clears staged image and dispatches to backend with caption
	origSend := sendImageDataFn
	defer func() { sendImageDataFn = origSend }()
	var gotChat, gotMIME, gotCaption string
	var gotData []byte
	sendImageDataFn = func(chatID string, data []byte, mimeType, caption string) {
		gotChat, gotData, gotMIME, gotCaption = chatID, data, mimeType, caption
	}
	ctx.CurrentReceiver = messages.Chat{Id: "628123@s.whatsapp.net", Name: "Test"}

	stageClipboardImage(clipboardImage{Data: minimalPNG, MIME: "image/png"})
	in.SetText("ini caption")
	EnterCommand(tcell.KeyEnter)

	if len(ctx.PendingImage) != 0 {
		t.Error("expected Enter to clear PendingImage after sending")
	}
	if in.GetLabel() != "" || in.GetText() != "" {
		t.Errorf("expected Enter to clear label and text, got label=%q text=%q", in.GetLabel(), in.GetText())
	}
	if gotChat != "628123@s.whatsapp.net" || gotMIME != "image/png" || gotCaption != "ini caption" || len(gotData) != len(minimalPNG) {
		t.Errorf("unexpected SendImageData args: chat=%q mime=%q caption=%q len=%d", gotChat, gotMIME, gotCaption, len(gotData))
	}
}
