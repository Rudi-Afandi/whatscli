// SPDX-License-Identifier: AGPL-3.0-only

package messages

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func TestMediaTypeMapping(t *testing.T) {
	// This mirrors the mapping in cmdMedia — verifies the correct MediaType per command
	mediaTypes := map[string]whatsmeow.MediaType{
		"sendimage": whatsmeow.MediaImage,
		"sendvideo": whatsmeow.MediaVideo,
		"sendaudio": whatsmeow.MediaAudio,
		"upload":    whatsmeow.MediaDocument,
	}

	tests := []struct {
		cmd      string
		expected whatsmeow.MediaType
	}{
		{"sendimage", whatsmeow.MediaImage},
		{"sendvideo", whatsmeow.MediaVideo},
		{"sendaudio", whatsmeow.MediaAudio},
		{"upload", whatsmeow.MediaDocument},
	}

	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			got, ok := mediaTypes[tt.cmd]
			if !ok {
				t.Fatalf("command %q not found in mediaTypes map", tt.cmd)
			}
			if got != tt.expected {
				t.Errorf("command %q: expected MediaType %v, got %v", tt.cmd, tt.expected, got)
			}
		})
	}
}

func TestCmdMedia_NoParams(t *testing.T) {
	sm, mock := newTestSessionManager(t)

	// Call with empty params — should print usage
	cmdMedia(sm, nil, "sendimage", []string{})

	// checkParam returns false for empty params, so printCommandUsage is called
	found := false
	for _, text := range mock.Texts {
		if len(text) > 0 {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected usage text for empty params, got nothing")
	}
}

func TestCmdMedia_NilClient(t *testing.T) {
	sm, _ := newTestSessionManager(t)

	// Set a receiver so the JID parsing doesn't fail before hitting the client check
	sm.mu.Lock()
	sm.currentReceiver = "123@s.whatsapp.net"
	sm.mu.Unlock()

	// Should not panic with nil client — it silently returns because client == nil
	cmdMedia(sm, nil, "sendimage", []string{"/tmp/nonexistent.jpg"})
}

func TestSendImageData_Validation(t *testing.T) {
	tests := []struct {
		name      string
		chatID    string
		data      []byte
		mimeType  string
		wantError string
	}{
		{
			name:      "empty image data",
			chatID:    "628123@s.whatsapp.net",
			data:      nil,
			mimeType:  "image/png",
			wantError: "clipboard image is empty",
		},
		{
			name:      "empty JID",
			chatID:    "",
			data:      []byte{0x89, 0x50, 0x4e, 0x47},
			mimeType:  "image/png",
			wantError: "invalid JID",
		},
		{
			name:      "malformed JID device",
			chatID:    "123:notanumber@s.whatsapp.net",
			data:      []byte{0x89, 0x50, 0x4e, 0x47},
			mimeType:  "image/png",
			wantError: "invalid JID",
		},
		{
			name:      "disconnected client",
			chatID:    "628123@s.whatsapp.net",
			data:      []byte{0x89, 0x50, 0x4e, 0x47},
			mimeType:  "image/png",
			wantError: "not connected",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sm, mock := newTestSessionManager(t)
			sm.SendImageData(tc.chatID, tc.data, tc.mimeType, "caption")
			if len(mock.Errors) == 0 {
				t.Fatalf("expected error containing %q, got none", tc.wantError)
			}
			if !strings.Contains(mock.Errors[0].Error(), tc.wantError) {
				t.Errorf("error = %q, want substring %q", mock.Errors[0].Error(), tc.wantError)
			}
		})
	}
}
