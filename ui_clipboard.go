// SPDX-License-Identifier: AGPL-3.0-only

package main

// ui_clipboard.go: reads images from the OS clipboard (screenshots, browser
// "Copy Image", or image files copied in Finder/file managers) and manages the
// staged image state on the input bar before the user presses Enter to send.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rivo/tview"
)

const (
	clipboardTimeout      = 5 * time.Second
	maxClipboardImageSize = 100 * 1024 * 1024 // 100 MB, matches messages.maxMediaSize
)

// errNoClipboardImage indicates that the OS clipboard does not currently hold
// an image (so Ctrl+v should fall back to normal text paste).
var errNoClipboardImage = errors.New("no image in clipboard")

// clipboardImage holds an image read from the OS clipboard.
type clipboardImage struct {
	Data []byte
	MIME string
	Name string // optional original file name when copied from a file manager
}

// Test seams for clipboard reads and image dispatch.
var (
	readClipboardImageFn = readClipboardImage
	safeReadClipboardFn  = safeReadClipboard
	sendImageDataFn      = func(chatID string, data []byte, mimeType, caption string) {
		ctx.SessionManager.SendImageData(chatID, data, mimeType, caption)
	}
)

// darwinClipboardScript inspects NSPasteboard on macOS via JXA. File URLs are
// checked before TIFF so copying an image file in Finder reads the real file
// rather than Finder's preview icon, and copying a non-image file does not
// fall through to its Finder icon.
const darwinClipboardScript = `
ObjC.import("AppKit");
ObjC.import("Foundation");
(function() {
  var pb = $.NSPasteboard.generalPasteboard;
  if (!pb || pb.isNil()) {
    return "";
  }
  var fileURL = pb.stringForType($.NSPasteboardTypeFileURL);
  if (fileURL && !fileURL.isNil()) {
    var u = $.NSURL.URLWithString(fileURL);
    if (u && !u.isNil()) {
      var fp = u.filePathURL;
      var p = (fp && !fp.isNil()) ? fp.path : u.path;
      if (p && !p.isNil()) {
        return "file\n" + ObjC.unwrap(p);
      }
    }
    return "";
  }
  var png = pb.dataForType($.NSPasteboardTypePNG);
  if (png && !png.isNil()) {
    return "image/png\n" + ObjC.unwrap(png.base64EncodedStringWithOptions(0));
  }
  var jpeg = pb.dataForType($("public.jpeg"));
  if (jpeg && !jpeg.isNil()) {
    return "image/jpeg\n" + ObjC.unwrap(jpeg.base64EncodedStringWithOptions(0));
  }
  var tiff = pb.dataForType($.NSPasteboardTypeTIFF);
  if (tiff && !tiff.isNil()) {
    var rep = $.NSBitmapImageRep.imageRepWithData(tiff);
    if (rep && !rep.isNil()) {
      var converted = rep.representationUsingTypeProperties($.NSBitmapImageFileTypePNG, $({}));
      if (converted && !converted.isNil()) {
        return "image/png\n" + ObjC.unwrap(converted.base64EncodedStringWithOptions(0));
      }
    }
  }
  return "";
})();
`

// windowsClipboardScript inspects the Windows clipboard via PowerShell.
const windowsClipboardScript = `
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$files = [System.Windows.Forms.Clipboard]::GetFileDropList()
if ($files -and $files.Count -gt 0) {
  Write-Output "file"
  Write-Output $files[0]
  exit 0
}
$img = [System.Windows.Forms.Clipboard]::GetImage()
if ($null -ne $img) {
  $ms = New-Object System.IO.MemoryStream
  $img.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png)
  Write-Output "image/png"
  Write-Output ([Convert]::ToBase64String($ms.ToArray()))
}
`

// readClipboardImage reads an image from the OS clipboard, or returns
// errNoClipboardImage when the clipboard has no image.
func readClipboardImage() (clipboardImage, error) {
	runCtx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		return readClipboardImageDarwin(runCtx)
	case "linux":
		return readClipboardImageLinux(runCtx)
	case "windows":
		return readClipboardImageWindows(runCtx)
	default:
		return clipboardImage{}, errNoClipboardImage
	}
}

func readClipboardImageDarwin(runCtx context.Context) (clipboardImage, error) {
	cmd := exec.CommandContext(runCtx, "osascript", "-l", "JavaScript", "-e", darwinClipboardScript)
	out, err := cmd.Output()
	if err != nil {
		return clipboardImage{}, errNoClipboardImage
	}
	return parseTaggedClipboardOutput(string(out))
}

func readClipboardImageWindows(runCtx context.Context) (clipboardImage, error) {
	cmd := exec.CommandContext(runCtx, "powershell", "-NoProfile", "-NonInteractive", "-STA", "-Command", windowsClipboardScript)
	out, err := cmd.Output()
	if err != nil {
		return clipboardImage{}, errNoClipboardImage
	}
	return parseTaggedClipboardOutput(string(out))
}

func readClipboardImageLinux(runCtx context.Context) (clipboardImage, error) {
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if _, err := exec.LookPath("wl-paste"); err == nil {
			if img, err := readLinuxClipboardTool(runCtx, "wl-paste",
				[]string{"--list-types"},
				func(mimeType string) []string { return []string{"--no-newline", "--type", mimeType} }); err == nil || !errors.Is(err, errNoClipboardImage) {
				return img, err
			}
		}
	}
	if _, err := exec.LookPath("xclip"); err == nil {
		return readLinuxClipboardTool(runCtx, "xclip",
			[]string{"-selection", "clipboard", "-t", "TARGETS", "-o"},
			func(mimeType string) []string { return []string{"-selection", "clipboard", "-t", mimeType, "-o"} })
	}
	return clipboardImage{}, errNoClipboardImage
}

func readLinuxClipboardTool(runCtx context.Context, bin string, listArgs []string, readArgs func(string) []string) (clipboardImage, error) {
	targetsOut, err := exec.CommandContext(runCtx, bin, listArgs...).Output()
	if err != nil {
		return clipboardImage{}, errNoClipboardImage
	}
	targets := make(map[string]bool)
	for _, line := range strings.Split(string(targetsOut), "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			targets[t] = true
		}
	}

	if targets["text/uri-list"] {
		out, err := exec.CommandContext(runCtx, bin, readArgs("text/uri-list")...).Output()
		if err == nil {
			if path, ok := parseURIListFirstFile(string(out)); ok {
				return readImageFile(path)
			}
		}
	}

	for _, mimeType := range []string{"image/png", "image/jpeg", "image/webp"} {
		if !targets[mimeType] {
			continue
		}
		data, err := exec.CommandContext(runCtx, bin, readArgs(mimeType)...).Output()
		if err != nil || len(data) == 0 {
			continue
		}
		if len(data) > maxClipboardImageSize {
			return clipboardImage{}, fmt.Errorf("clipboard image too large: %d MB (max 100 MB)", len(data)/(1024*1024))
		}
		return clipboardImage{Data: data, MIME: mimeType}, nil
	}
	return clipboardImage{}, errNoClipboardImage
}

// parseTaggedClipboardOutput parses the two-line format produced by the macOS
// and Windows helper scripts: "<kind>\n<payload>" where kind is "file" or an
// image MIME type with base64 payload.
func parseTaggedClipboardOutput(raw string) (clipboardImage, error) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if trimmed == "" {
		return clipboardImage{}, errNoClipboardImage
	}
	kind, payload, ok := strings.Cut(trimmed, "\n")
	if !ok {
		return clipboardImage{}, errNoClipboardImage
	}
	kind = strings.TrimSpace(kind)
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return clipboardImage{}, errNoClipboardImage
	}

	if kind == "file" {
		return readImageFile(payload)
	}
	if !strings.HasPrefix(kind, "image/") {
		return clipboardImage{}, errNoClipboardImage
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) == 0 {
		return clipboardImage{}, errNoClipboardImage
	}
	if len(data) > maxClipboardImageSize {
		return clipboardImage{}, fmt.Errorf("clipboard image too large: %d MB (max 100 MB)", len(data)/(1024*1024))
	}
	return clipboardImage{Data: data, MIME: kind}, nil
}

// parseURIListFirstFile extracts the first local file:// path from an RFC 2483
// text/uri-list payload.
func parseURIListFirstFile(raw string) (string, bool) {
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Scheme != "file" || u.Path == "" {
			continue
		}
		return u.Path, true
	}
	return "", false
}

// isImageFileExt reports whether path has a supported image file extension.
func isImageFileExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

// readImageFile reads a copied image file from disk after verifying its
// extension, file type, size limit, and content MIME type.
func readImageFile(path string) (clipboardImage, error) {
	if !isImageFileExt(path) {
		return clipboardImage{}, errNoClipboardImage
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return clipboardImage{}, errNoClipboardImage
	}
	if fi.Size() == 0 {
		return clipboardImage{}, errNoClipboardImage
	}
	if fi.Size() > maxClipboardImageSize {
		return clipboardImage{}, fmt.Errorf("clipboard image too large: %d MB (max 100 MB)", fi.Size()/(1024*1024))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return clipboardImage{}, fmt.Errorf("failed to read clipboard image file: %w", err)
	}
	detected := http.DetectContentType(data)
	if !strings.HasPrefix(detected, "image/") {
		// Fall back to extension only if content is a WebP (older net/http
		// handles WebP too, but keep explicit check for safety).
		if bytes.HasPrefix(data, []byte("RIFF")) && len(data) >= 12 && bytes.Equal(data[8:12], []byte("WEBP")) {
			detected = "image/webp"
		} else {
			return clipboardImage{}, errNoClipboardImage
		}
	}
	if extMIME := mime.TypeByExtension(filepath.Ext(path)); strings.HasPrefix(extMIME, "image/") && detected == "application/octet-stream" {
		detected = extMIME
	}
	return clipboardImage{
		Data: data,
		MIME: detected,
		Name: filepath.Base(path),
	}, nil
}

// formatByteSize formats n bytes into a compact human-readable string.
func formatByteSize(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%d KB", (n+512)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// pendingImageLabel returns the styled InputField label for a staged image.
func pendingImageLabel(img clipboardImage) string {
	badge := fmt.Sprintf("[Image %s | Enter: send, Esc: cancel]", formatByteSize(len(img.Data)))
	return "[yellow::b]" + tview.Escape(badge) + "[-::-] "
}

// stageClipboardImage attaches img to the input bar so the user can add an
// optional caption and press Enter to send (or Esc to cancel). UI goroutine only.
func stageClipboardImage(img clipboardImage) {
	ctx.PendingImage = img.Data
	ctx.PendingImageMIME = img.MIME
	ctx.PendingImageName = img.Name
	ctx.TextInput.SetLabel(pendingImageLabel(img))
	ctx.TextInput.SetPlaceholder("Optional caption, press Enter to send...")
	if ctx.TextView != nil {
		ResetMsgSelection()
	}
	if ctx.App != nil {
		ctx.App.SetFocus(ctx.TextInput)
	}
}

// clearPendingImage removes any staged clipboard image from the input bar.
// UI goroutine only.
func clearPendingImage() {
	ctx.PendingImage = nil
	ctx.PendingImageMIME = ""
	ctx.PendingImageName = ""
	ctx.TextInput.SetLabel("")
	ctx.TextInput.SetPlaceholder("")
}
