// SPDX-License-Identifier: AGPL-3.0-only

package messages

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// maxMediaSize bounds outgoing media uploads to prevent OOM (audit S-3).
const maxMediaSize = 100 * 1024 * 1024 // 100 MB

func cmdMedia(sm *SessionManager, client *whatsmeow.Client, cmdName string, params []string) {
	if checkParam(params, 1) {
		filePath := strings.Join(params, " ")
		sm.mu.RLock()
		receiver := sm.currentReceiver
		sm.mu.RUnlock()

		jid, err := types.ParseJID(receiver)
		if err != nil {
			sm.uiHandler.PrintError(fmt.Errorf("invalid JID: %v", err))
			return
		}

		if client != nil {
			// S-3: Check file size before reading to prevent OOM
			fi, err := os.Stat(filePath)
			if err != nil {
				sm.uiHandler.PrintError(fmt.Errorf("failed to stat file: %v", err))
				return
			}
			if fi.Size() > maxMediaSize {
				sm.uiHandler.PrintError(fmt.Errorf("file too large: %d MB (max 100 MB)", fi.Size()/(1024*1024)))
				return
			}

			data, err := os.ReadFile(filePath)
			if err != nil {
				sm.uiHandler.PrintError(fmt.Errorf("failed to read file: %v", err))
				return
			}

			// CQ-4: Auto-detect MIME type from file content and extension
			detectedMIME := detectMIME(filePath, data)

			// Map command to correct media type for upload
			mediaTypes := map[string]whatsmeow.MediaType{
				"sendimage": whatsmeow.MediaImage,
				"sendvideo": whatsmeow.MediaVideo,
				"sendaudio": whatsmeow.MediaAudio,
				"upload":    whatsmeow.MediaDocument,
			}
			mediaType := mediaTypes[cmdName]

			var msg *waProto.Message
			uploaded, err := client.Upload(context.Background(), data, mediaType)
			if err != nil {
				sm.uiHandler.PrintError(fmt.Errorf("failed to upload: %v", err))
				return
			}

			switch cmdName {
			case "sendimage":
				msg = &waProto.Message{
					ImageMessage: &waProto.ImageMessage{
						URL:           proto.String(uploaded.URL),
						DirectPath:    proto.String(uploaded.DirectPath),
						MediaKey:      uploaded.MediaKey,
						Mimetype:      proto.String(detectedMIME),
						FileEncSHA256: uploaded.FileEncSHA256,
						FileSHA256:    uploaded.FileSHA256,
						FileLength:    proto.Uint64(uint64(len(data))),
					},
				}
			case "sendvideo":
				msg = &waProto.Message{
					VideoMessage: &waProto.VideoMessage{
						URL:           proto.String(uploaded.URL),
						DirectPath:    proto.String(uploaded.DirectPath),
						MediaKey:      uploaded.MediaKey,
						Mimetype:      proto.String(detectedMIME),
						FileEncSHA256: uploaded.FileEncSHA256,
						FileSHA256:    uploaded.FileSHA256,
						FileLength:    proto.Uint64(uint64(len(data))),
					},
				}
			case "sendaudio":
				msg = &waProto.Message{
					AudioMessage: &waProto.AudioMessage{
						URL:           proto.String(uploaded.URL),
						DirectPath:    proto.String(uploaded.DirectPath),
						MediaKey:      uploaded.MediaKey,
						Mimetype:      proto.String(detectedMIME),
						FileEncSHA256: uploaded.FileEncSHA256,
						FileSHA256:    uploaded.FileSHA256,
						FileLength:    proto.Uint64(uint64(len(data))),
						PTT:           proto.Bool(true),
					},
				}
			default:
				msg = &waProto.Message{
					DocumentMessage: &waProto.DocumentMessage{
						URL:           proto.String(uploaded.URL),
						DirectPath:    proto.String(uploaded.DirectPath),
						MediaKey:      uploaded.MediaKey,
						Mimetype:      proto.String(detectedMIME),
						FileEncSHA256: uploaded.FileEncSHA256,
						FileSHA256:    uploaded.FileSHA256,
						FileLength:    proto.Uint64(uint64(len(data))),
						FileName:      proto.String(filepath.Base(filePath)),
					},
				}
			}

			resp, err := client.SendMessage(context.Background(), jid, msg)
			if err != nil {
				sm.uiHandler.PrintError(fmt.Errorf("failed to send media: %v", err))
			} else {
				sm.uiHandler.PrintText("Media sent: " + resp.ID)
				sm.storeSentMedia(client, receiver, resp.ID, resp.Timestamp, msg, data)
			}
		}
	} else {
		sm.printCommandUsage(cmdName, "<filepath>")
	}
}

// SendImageData uploads and sends an in-memory image (for example pasted from
// the OS clipboard) to chatID with an optional caption. Validation runs
// synchronously; upload and send run in a goroutine bound to rootContext().
func (sm *SessionManager) SendImageData(chatID string, data []byte, mimeType, caption string) {
	if len(data) == 0 {
		sm.uiHandler.PrintError(errors.New("clipboard image is empty"))
		return
	}
	if len(data) > maxMediaSize {
		sm.uiHandler.PrintError(fmt.Errorf("file too large: %d MB (max 100 MB)", len(data)/(1024*1024)))
		return
	}
	jid, err := types.ParseJID(chatID)
	if err != nil || jid.IsEmpty() {
		sm.uiHandler.PrintError(fmt.Errorf("invalid JID: %v", err))
		return
	}
	if client := sm.getClient(); client == nil || !client.IsConnected() {
		sm.uiHandler.PrintError(errors.New("not connected to WhatsApp"))
		return
	}
	if mimeType == "" {
		mimeType = detectMIME("", data)
	}
	if !strings.HasPrefix(mimeType, "image/") {
		sm.uiHandler.PrintError(fmt.Errorf("unsupported clipboard image type: %s", mimeType))
		return
	}

	payload := append([]byte(nil), data...)
	runCtx := sm.rootContext()

	go func() {
		client := sm.getClient()
		if client == nil || !client.IsConnected() {
			sm.uiHandler.PrintError(errors.New("not connected to WhatsApp"))
			return
		}
		uploaded, err := client.Upload(runCtx, payload, whatsmeow.MediaImage)
		if err != nil {
			sm.uiHandler.PrintError(fmt.Errorf("failed to upload image: %w", err))
			return
		}
		imgMsg := &waProto.ImageMessage{
			URL:           proto.String(uploaded.URL),
			DirectPath:    proto.String(uploaded.DirectPath),
			MediaKey:      uploaded.MediaKey,
			Mimetype:      proto.String(mimeType),
			FileEncSHA256: uploaded.FileEncSHA256,
			FileSHA256:    uploaded.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(payload))),
		}
		if caption != "" {
			imgMsg.Caption = proto.String(caption)
		}
		msg := &waProto.Message{ImageMessage: imgMsg}
		resp, err := client.SendMessage(runCtx, jid, msg)
		if err != nil {
			sm.uiHandler.PrintError(fmt.Errorf("failed to send image: %w", err))
			return
		}
		sm.storeSentMedia(client, chatID, resp.ID, resp.Timestamp, msg, payload)
	}()
}

// detectMIME returns the MIME type for a file, preferring extension-based
// detection and falling back to content sniffing (audit CQ-4).
func detectMIME(path string, data []byte) string {
	// 1. Try extension-based detection
	ext := filepath.Ext(path)
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
	}
	// 2. Fall back to content sniffing
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}

// storeSentMedia persists an outgoing media message (including download
// metadata) and shows it in the open chat, mirroring sendText.
func (sm *SessionManager) storeSentMedia(client *whatsmeow.Client, chatID string, id types.MessageID, ts time.Time, waMsg *waProto.Message, rawData []byte) {
	text, _ := extractMessageContent(waMsg)
	if ts.IsZero() {
		ts = time.Now()
	}
	contactID := ""
	if client != nil && client.Store != nil && client.Store.ID != nil {
		contactID = client.Store.ID.String()
	}
	newMsg := Message{
		Id:           id,
		ChatId:       chatID,
		FromMe:       true,
		Timestamp:    uint64(ts.Unix()),
		Text:         text,
		ContactId:    contactID,
		ContactName:  "Me",
		ContactShort: "Me",
	}
	if err := attachMediaInfo(&newMsg, waMsg); err != nil {
		sm.uiHandler.PrintError(fmt.Errorf("sent media %s: %w", id, err))
	}
	if p := saveInlinePreviewCopy(newMsg, rawData); p != "" {
		newMsg.LocalPath = p
	}
	if _, err := sm.db.AddMessage(newMsg); err != nil {
		sm.uiHandler.PrintError(fmt.Errorf("failed to save sent media: %w", err))
		return
	}
	if newMsg.LocalPath != "" {
		_, _ = sm.db.SetLocalPath(newMsg.ChatId, newMsg.Id, newMsg.LocalPath)
	}
	sm.mu.RLock()
	isCurrent := sm.currentReceiver == chatID
	sm.mu.RUnlock()
	if isCurrent {
		sm.uiHandler.NewMessage(newMsg)
	}
}
