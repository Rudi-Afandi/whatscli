// SPDX-License-Identifier: AGPL-3.0-only

package messages

import (
	"container/heap"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PalWorks/whatscli/config"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

type syncMockUiHandler struct {
	*MockUiHandler
	mu sync.Mutex
}

func (s *syncMockUiHandler) NewScreen(msgs []Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MockUiHandler.NewScreen(msgs)
}

func (s *syncMockUiHandler) PrintError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MockUiHandler.PrintError(err)
}

func (s *syncMockUiHandler) errorCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.MockUiHandler.Errors)
}

func newConcurrentTestSessionManager(t *testing.T) (*SessionManager, *syncMockUiHandler) {
	t.Helper()
	db := newSingleConnDB(t)
	md := &MessageDatabase{}
	if err := md.InitWithDB(db); err != nil {
		t.Fatalf("InitWithDB failed: %v", err)
	}
	mock := &syncMockUiHandler{MockUiHandler: NewMockUiHandler()}
	sm := &SessionManager{
		db:             md,
		uiHandler:      mock,
		priorityQueue:  make(PriorityQueue, 0),
		convByJID:      make(map[string]*Conversation),
		CommandChannel: make(chan Command, 10),
	}
	heap.Init(&sm.priorityQueue)
	return sm, mock
}

type fakeInlineDownloader struct {
	mu      sync.Mutex
	calls   int
	payload []byte
	err     error
}

func (f *fakeInlineDownloader) DownloadToFile(_ context.Context, _ whatsmeow.DownloadableMessage, file whatsmeow.File) error {
	f.mu.Lock()
	f.calls++
	err := f.err
	payload := f.payload
	f.mu.Unlock()
	if err != nil {
		return err
	}
	_, werr := file.Write(payload)
	return werr
}

func (f *fakeInlineDownloader) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func imageMediaMsg(t *testing.T, id, chatID string, ts uint64) Message {
	t.Helper()
	wa := &waE2E.Message{
		ImageMessage: &waE2E.ImageMessage{
			DirectPath: proto.String("/v/t62.7118-24/img"),
			MediaKey:   []byte{1, 2, 3, 4},
			Mimetype:   proto.String("image/png"),
			Caption:    proto.String("hello"),
		},
	}
	msg := Message{Id: id, ChatId: chatID, Timestamp: ts, Text: "[IMAGE] hello"}
	if err := attachMediaInfo(&msg, wa); err != nil {
		t.Fatal(err)
	}
	return msg
}

func stickerMediaMsg(t *testing.T, id, chatID string, ts uint64) Message {
	t.Helper()
	wa := &waE2E.Message{
		StickerMessage: &waE2E.StickerMessage{
			DirectPath: proto.String("/v/t62.15575-24/stk"),
			MediaKey:   []byte{5, 6, 7, 8},
			Mimetype:   proto.String("image/webp"),
		},
	}
	msg := Message{Id: id, ChatId: chatID, Timestamp: ts, Text: "[STICKER]"}
	if err := attachMediaInfo(&msg, wa); err != nil {
		t.Fatal(err)
	}
	return msg
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func TestPrefetchInlineMedia_DownloadsImagesAndStickers(t *testing.T) {
	origGeneral := *config.Config.General
	origDebounce := inlinePrefetchDebounce
	t.Cleanup(func() {
		*config.Config.General = origGeneral
		inlinePrefetchDebounce = origDebounce
	})

	downloadsDir := t.TempDir()
	cacheDir := t.TempDir()
	config.Config.General.PreviewPath = downloadsDir
	config.Config.General.DownloadPath = downloadsDir
	config.Config.General.InlineCachePath = cacheDir
	config.Config.General.InlineMedia = "auto"
	config.Config.General.InlinePrefetchLimit = 5
	inlinePrefetchDebounce = 0

	sm, mock := newConcurrentTestSessionManager(t)
	dl := &fakeInlineDownloader{payload: []byte("PNGDATA")}
	sm.inlineDownloaderOverride = dl
	t.Cleanup(func() { sm.Shutdown() })

	chatID := "c@s.whatsapp.net"
	// Older image outside the newest inlinePrefetchWindow (15 messages) must NOT auto-download.
	oldImg := imageMediaMsg(t, "OLD_IMG", chatID, 1)
	addTestMsg(t, sm.db, oldImg)
	for i := 0; i < inlinePrefetchWindow; i++ {
		addTestMsg(t, sm.db, Message{
			Id:        "TXT_" + string(rune('A'+i)),
			ChatId:    chatID,
			Timestamp: uint64(10 + i),
			Text:      "hello",
		})
	}

	img := imageMediaMsg(t, "IMG1", chatID, 100)
	stk := stickerMediaMsg(t, "STK1", chatID, 110)
	doc := docMsg(t, "DOC1", "report.pdf")
	doc.ChatId = chatID
	doc.Timestamp = 120
	revoked := imageMediaMsg(t, "REV1", chatID, 130)
	revoked.Text = RevokedText

	addTestMsg(t, sm.db, img)
	addTestMsg(t, sm.db, stk)
	addTestMsg(t, sm.db, doc)
	addTestMsg(t, sm.db, revoked)

	sm.setCurrentReceiver(chatID)

	waitForCondition(t, 3*time.Second, func() bool {
		m1, _, _ := sm.db.GetMessage("IMG1")
		m2, _, _ := sm.db.GetMessage("STK1")
		return m1.LocalPath != "" && m2.LocalPath != ""
	})

	if got := dl.callCount(); got != 2 {
		t.Errorf("downloader called %d times, want 2 (recent image + sticker only)", got)
	}
	mOld, _, _ := sm.db.GetMessage("OLD_IMG")
	if mOld.LocalPath != "" {
		t.Errorf("older image outside recent window should not be auto-prefetched, got %q", mOld.LocalPath)
	}
	mDoc, _, _ := sm.db.GetMessage("DOC1")
	if mDoc.LocalPath != "" {
		t.Errorf("document should not be auto-prefetched, got LocalPath=%q", mDoc.LocalPath)
	}
	mImg, _, _ := sm.db.GetMessage("IMG1")
	if filepath.Dir(mImg.LocalPath) != cacheDir {
		t.Errorf("IMG1 must be saved in cacheDir (%q), got %q", cacheDir, mImg.LocalPath)
	}
	if _, err := os.Stat(mImg.LocalPath); err != nil {
		t.Errorf("IMG1 file missing: %v", err)
	}
	// Downloads folder must remain completely untouched.
	if entries, err := os.ReadDir(downloadsDir); err != nil || len(entries) != 0 {
		t.Errorf("downloadsDir should stay empty, got entries=%d err=%v", len(entries), err)
	}
	if mock.errorCount() != 0 {
		t.Errorf("unexpected UI errors: %v", mock.Errors)
	}

	// Re-selecting the same chat reuses LocalPath without downloading again.
	sm.setCurrentReceiver(chatID)
	time.Sleep(50 * time.Millisecond)
	if got := dl.callCount(); got != 2 {
		t.Errorf("re-open should reuse cached files, downloader calls = %d", got)
	}
}

func TestPrefetchInlineMedia_SkipsChatWhenSwitchedDuringDebounce(t *testing.T) {
	origGeneral := *config.Config.General
	origDebounce := inlinePrefetchDebounce
	t.Cleanup(func() {
		*config.Config.General = origGeneral
		inlinePrefetchDebounce = origDebounce
	})

	config.Config.General.InlineCachePath = t.TempDir()
	config.Config.General.InlineMedia = "auto"
	config.Config.General.InlinePrefetchLimit = 5
	inlinePrefetchDebounce = 80 * time.Millisecond

	sm, _ := newConcurrentTestSessionManager(t)
	dl := &fakeInlineDownloader{payload: []byte("PNGDATA")}
	sm.inlineDownloaderOverride = dl
	t.Cleanup(func() { sm.Shutdown() })

	addTestMsg(t, sm.db, imageMediaMsg(t, "IMG_SKIP", "chat1@s.whatsapp.net", 100))
	addTestMsg(t, sm.db, Message{Id: "TXT2", ChatId: "chat2@s.whatsapp.net", Timestamp: 100, Text: "hi"})

	sm.setCurrentReceiver("chat1@s.whatsapp.net")
	// Immediately move to chat2 before debounce expires.
	sm.setCurrentReceiver("chat2@s.whatsapp.net")

	time.Sleep(150 * time.Millisecond)
	if got := dl.callCount(); got != 0 {
		t.Errorf("skipped chat should not download during debounce, calls = %d", got)
	}
}

func TestPrefetchInlineMedia_DisabledWhenOff(t *testing.T) {
	origGeneral := *config.Config.General
	t.Cleanup(func() { *config.Config.General = origGeneral })

	config.Config.General.PreviewPath = t.TempDir()
	config.Config.General.InlineMedia = "off"

	sm, _ := newConcurrentTestSessionManager(t)
	dl := &fakeInlineDownloader{payload: []byte("PNGDATA")}
	sm.inlineDownloaderOverride = dl
	t.Cleanup(func() { sm.Shutdown() })

	chatID := "c@s.whatsapp.net"
	addTestMsg(t, sm.db, imageMediaMsg(t, "IMG1", chatID, 100))
	sm.setCurrentReceiver(chatID)
	time.Sleep(50 * time.Millisecond)

	if got := dl.callCount(); got != 0 {
		t.Errorf("InlineMedia=off must not download, calls = %d", got)
	}
}

func TestPrefetchInlineMedia_FailureSilentAndNotRetried(t *testing.T) {
	origGeneral := *config.Config.General
	origDebounce := inlinePrefetchDebounce
	t.Cleanup(func() {
		*config.Config.General = origGeneral
		inlinePrefetchDebounce = origDebounce
	})

	config.Config.General.InlineCachePath = t.TempDir()
	config.Config.General.InlineMedia = "auto"
	config.Config.General.InlinePrefetchLimit = 5
	inlinePrefetchDebounce = 0

	sm, mock := newConcurrentTestSessionManager(t)
	dl := &fakeInlineDownloader{err: errors.New("410 gone")}
	sm.inlineDownloaderOverride = dl
	t.Cleanup(func() { sm.Shutdown() })

	chatID := "c@s.whatsapp.net"
	addTestMsg(t, sm.db, stickerMediaMsg(t, "STK_FAIL", chatID, 100))

	sm.setCurrentReceiver(chatID)
	waitForCondition(t, 3*time.Second, func() bool {
		sm.mu.RLock()
		defer sm.mu.RUnlock()
		return sm.inlineFailed["STK_FAIL"]
	})
	if mock.errorCount() != 0 {
		t.Errorf("background prefetch failure must be silent, got errors: %v", mock.Errors)
	}

	// Re-selecting chat must not retry the failed message.
	sm.setCurrentReceiver(chatID)
	time.Sleep(50 * time.Millisecond)
	if got := dl.callCount(); got != 1 {
		t.Errorf("failed message should not be retried, calls = %d", got)
	}
}

func TestCmdShow_AllowsSticker(t *testing.T) {
	sm, mock := newTestSessionManager(t)
	stk := stickerMediaMsg(t, "STK1", "c@s.whatsapp.net", 100)
	addTestMsg(t, sm.db, stk)

	cmdShow(sm, nil, "show", []string{"STK1"})
	if len(mock.Errors) != 1 || !strings.Contains(mock.Errors[0].Error(), "not connected") {
		t.Fatalf("expected offline error (passing sticker kind check), got %v", mock.Errors)
	}
}

func TestPruneInlineCache_AgeAndSize(t *testing.T) {
	dir := t.TempDir()
	protected := t.TempDir()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	writeSized := func(name string, size int, age time.Duration) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}

	expired := writeSized("expired.jpg", 100, 10*24*time.Hour)
	oldest := writeSized("oldest.jpg", 600, 3*24*time.Hour)
	middle := writeSized("middle.jpg", 600, 2*24*time.Hour)
	newest := writeSized("newest.jpg", 600, 1*time.Hour)

	// Subdirectory and symlink must be left untouched.
	subDir := filepath.Join(dir, "nested")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(subDir, "keep.jpg")
	if err := os.WriteFile(subFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(protected, "outside.jpg")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.jpg")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Fatal(err)
	}

	// Max age = 7d removes expired.jpg; max size = 1000 bytes removes oldest.jpg
	// and middle.jpg so remaining regular files total 600 <= 1000.
	removed, freed, err := pruneInlineCache(dir, 1000, 7*24*time.Hour, now, protected)
	if err != nil {
		t.Fatalf("pruneInlineCache: %v", err)
	}
	if removed != 3 || freed != 1300 {
		t.Errorf("removed=%d freed=%d, want removed=3 freed=1300", removed, freed)
	}

	for _, gone := range []string{expired, oldest, middle} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed", gone)
		}
	}
	for _, kept := range []string{newest, subFile, outsideFile} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("expected %s to remain: %v", kept, err)
		}
	}
	if _, err := os.Lstat(linkPath); err != nil {
		t.Errorf("expected symlink %s to remain untouched: %v", linkPath, err)
	}
}

func TestClearInlineCache_RefusesProtectedDirs(t *testing.T) {
	downloads := t.TempDir()
	keep := filepath.Join(downloads, "important.pdf")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := clearInlineCache(downloads, downloads); err == nil {
		t.Fatal("clearInlineCache must refuse when dir equals protected Downloads")
	}
	if _, _, err := pruneInlineCache(downloads, 1, time.Second, time.Now(), downloads); err == nil {
		t.Fatal("pruneInlineCache must refuse when dir equals protected Downloads")
	}

	// Symlinked cache path must also be refused.
	parent := t.TempDir()
	symCache := filepath.Join(parent, "cache-link")
	if err := os.Symlink(downloads, symCache); err != nil {
		t.Fatal(err)
	}
	if _, _, err := clearInlineCache(symCache, downloads); err == nil {
		t.Fatal("clearInlineCache must refuse symlinked cache directory")
	}

	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("protected file was deleted: %v", err)
	}
}

func TestCmdClearCache(t *testing.T) {
	origGeneral := *config.Config.General
	t.Cleanup(func() { *config.Config.General = origGeneral })

	cacheDir := t.TempDir()
	downloadsDir := t.TempDir()
	config.Config.General.InlineCachePath = cacheDir
	config.Config.General.DownloadPath = downloadsDir
	config.Config.General.PreviewPath = downloadsDir

	if err := os.WriteFile(filepath.Join(cacheDir, "a.jpg"), make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "b.webp"), make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}

	sm, mock := newTestSessionManager(t)
	handler, ok := commandRegistry["clear-cache"]
	if !ok {
		t.Fatal("clear-cache command not registered")
	}

	handler(sm, nil, "clear-cache", nil)
	if len(mock.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", mock.Errors)
	}
	if len(mock.Texts) != 1 || !strings.Contains(mock.Texts[0], "Cleared 2 cached inline file(s)") {
		t.Fatalf("unexpected output: %v", mock.Texts)
	}

	// Second call reports already empty.
	handler(sm, nil, "clear-cache", nil)
	if len(mock.Texts) != 2 || !strings.Contains(mock.Texts[1], "already empty") {
		t.Fatalf("second call output = %v, want 'already empty'", mock.Texts)
	}
}
