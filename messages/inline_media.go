// SPDX-License-Identifier: AGPL-3.0-only

package messages

// inline_media.go: background prefetching of recent image and sticker
// attachments for the currently open chat so the UI can display them inline
// without requiring the user to press 'o' or 's'. Previews are stored in a
// dedicated cache folder (InlineCachePath) rather than the user's Downloads
// directory, and only the newest screenful of messages is prefetched.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/PalWorks/whatscli/config"
)

const (
	// inlinePrefetchWindow limits prefetch scanning to the newest N messages
	// of the open chat (roughly the bottom screenful), so older history is
	// never downloaded automatically.
	inlinePrefetchWindow = 15
	// defaultInlinePrefetchLimit caps how many recent images/stickers are
	// auto-downloaded per opened chat when InlinePrefetchLimit is unset.
	defaultInlinePrefetchLimit = 5
	// inlinePrefetchConcurrency bounds simultaneous background media downloads.
	inlinePrefetchConcurrency = 3
)

// inlinePrefetchDebounce waits briefly before starting network downloads so
// rapidly arrowing past chats in the sidebar does not trigger downloads for
// chats the user did not stop on. Overridable in tests.
var inlinePrefetchDebounce = 250 * time.Millisecond

// InlineMediaEnabled reports whether inline image/sticker rendering is enabled
// in configuration.
func InlineMediaEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(config.Config.General.InlineMedia), "off")
}

// isInlineMediaKind reports whether kind can be rendered inline in the chat.
func isInlineMediaKind(kind string) bool {
	return kind == MediaKindImage || kind == MediaKindSticker
}

// inlineCacheDir returns the target directory for auto-fetched inline media
// previews (keeping the user's Downloads folder clean).
func inlineCacheDir() string {
	if d := strings.TrimSpace(config.Config.General.InlineCachePath); d != "" {
		return d
	}
	return config.Config.General.PreviewPath
}

// inlinePrefetchLimit returns the configured per-chat prefetch cap.
func inlinePrefetchLimit() int {
	if config.Config.General.InlinePrefetchLimit < 0 {
		return 0
	}
	if config.Config.General.InlinePrefetchLimit == 0 {
		return 0
	}
	return config.Config.General.InlinePrefetchLimit
}

// inlinePrefetchSemaphore returns the lazily initialized concurrency limiter.
func (sm *SessionManager) inlinePrefetchSemaphore() chan struct{} {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.inlineSem == nil {
		sm.inlineSem = make(chan struct{}, inlinePrefetchConcurrency)
	}
	return sm.inlineSem
}

// inlineMediaDownloader returns the active mediaDownloader (test seam or
// connected whatsmeow client), or nil when offline.
func (sm *SessionManager) inlineMediaDownloader() mediaDownloader {
	if sm.inlineDownloaderOverride != nil {
		return sm.inlineDownloaderOverride
	}
	client := sm.getClient()
	if client == nil || !client.IsConnected() {
		return nil
	}
	return client
}

// hasReusableInlineFile reports whether msg already has a safe local file on
// disk inside any of dirs.
func hasReusableInlineFile(msg Message, dirs ...string) bool {
	if msg.LocalPath == "" {
		return false
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if _, ok := reusableLocalPath(msg.LocalPath, dir); ok {
			return true
		}
	}
	return false
}

// prefetchInlineMedia schedules background downloads for recent image/sticker
// messages within the newest inlinePrefetchWindow messages of msgs (capped at
// InlinePrefetchLimit) that are not yet cached on disk. Downloads wait briefly
// for chat selection to settle, run under rootContext(), never hold sm.mu
// during I/O, and refresh the open chat once each file is saved.
func (sm *SessionManager) prefetchInlineMedia(chatID string, msgs []Message) {
	if chatID == "" || len(msgs) == 0 || !InlineMediaEnabled() {
		return
	}
	limit := inlinePrefetchLimit()
	if limit <= 0 {
		return
	}
	cacheDir := inlineCacheDir()
	if cacheDir == "" {
		return
	}
	if sm.inlineMediaDownloader() == nil {
		return
	}

	previewDir := config.Config.General.PreviewPath
	downloadDir := config.Config.General.DownloadPath

	startIdx := len(msgs) - inlinePrefetchWindow
	if startIdx < 0 {
		startIdx = 0
	}

	var candidates []Message
	for i := len(msgs) - 1; i >= startIdx && len(candidates) < limit; i-- {
		m := msgs[i]
		if !isInlineMediaKind(m.MediaKind) || m.Text == RevokedText {
			continue
		}
		if hasReusableInlineFile(m, cacheDir, previewDir, downloadDir) {
			continue
		}
		if _, err := downloadableFromMessage(m); err != nil {
			continue
		}
		candidates = append(candidates, m)
	}
	if len(candidates) == 0 {
		return
	}

	var batch []Message
	sm.mu.Lock()
	if sm.inlineInFlight == nil {
		sm.inlineInFlight = make(map[string]bool)
	}
	if sm.inlineFailed == nil {
		sm.inlineFailed = make(map[string]bool)
	}
	for _, m := range candidates {
		if sm.inlineInFlight[m.Id] || sm.inlineFailed[m.Id] {
			continue
		}
		sm.inlineInFlight[m.Id] = true
		batch = append(batch, m)
	}
	sm.mu.Unlock()

	if len(batch) == 0 {
		return
	}

	sem := sm.inlinePrefetchSemaphore()
	ctx := sm.rootContext()
	debounce := inlinePrefetchDebounce

	for _, msg := range batch {
		msg := msg
		go func() {
			defer func() {
				sm.mu.Lock()
				delete(sm.inlineInFlight, msg.Id)
				sm.mu.Unlock()
			}()

			if debounce > 0 {
				timer := time.NewTimer(debounce)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}

			// Skip if the user already moved to another chat.
			if sm.refreshTarget(chatID) == "" {
				return
			}

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			if sm.refreshTarget(chatID) == "" {
				return
			}

			dl := sm.inlineMediaDownloader()
			if dl == nil {
				return
			}

			path, err := downloadMedia(ctx, dl, msg, cacheDir)
			if err != nil {
				if ctx.Err() == nil {
					sm.mu.Lock()
					sm.inlineFailed[msg.Id] = true
					sm.mu.Unlock()
				}
				return
			}

			if path != msg.LocalPath && sm.db != nil {
				_, _ = sm.db.SetLocalPath(msg.ChatId, msg.Id, path)
			}

			if sm.refreshTarget(msg.ChatId) != "" {
				sm.uiHandler.NewScreen(sm.getMessages(msg.ChatId))
			}
		}()
	}
}

// saveInlinePreviewCopy writes raw image bytes for an outgoing image into
// InlineCachePath using atomic temp-file + rename so the sent image renders
// inline immediately without re-downloading it or cluttering Downloads.
func saveInlinePreviewCopy(msg Message, data []byte) string {
	if !InlineMediaEnabled() || !isInlineMediaKind(msg.MediaKind) || len(data) == 0 {
		return ""
	}
	dir := inlineCacheDir()
	if dir == "" {
		return ""
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	name := downloadFileName(msg)
	full, err := safeJoin(dir, name)
	if err != nil {
		return ""
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), partFilePattern)
	if err != nil {
		return ""
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return ""
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ""
	}
	if err := os.Rename(tmpName, full); err != nil {
		_ = os.Remove(tmpName)
		return ""
	}
	return full
}

// isDedicatedCacheDir verifies that dir is a non-empty, non-symlink directory
// that does not resolve to filesystem root or any protected directory (such as
// DownloadPath, PreviewPath, or the user's home directory).
func isDedicatedCacheDir(dir string, protected ...string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", errors.New("inline_cache_path is not configured")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve cache directory: %w", err)
	}
	cleanDir := filepath.Clean(absDir)
	if cleanDir == string(filepath.Separator) || cleanDir == filepath.VolumeName(cleanDir)+string(filepath.Separator) {
		return "", errors.New("refusing to clean root directory")
	}
	if fi, err := os.Lstat(cleanDir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("refusing to clean symlinked inline_cache_path")
		}
		if !fi.IsDir() {
			return "", errors.New("inline_cache_path is not a directory")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	resolvedDir := cleanDir
	if r, err := filepath.EvalSymlinks(cleanDir); err == nil {
		resolvedDir = filepath.Clean(r)
	}

	for _, p := range protected {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		absP, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		cleanP := filepath.Clean(absP)
		resolvedP := cleanP
		if r, err := filepath.EvalSymlinks(cleanP); err == nil {
			resolvedP = filepath.Clean(r)
		}
		if cleanDir == cleanP || resolvedDir == resolvedP {
			return "", fmt.Errorf("refusing to clean inline_cache_path %q because it matches a protected directory", dir)
		}
	}
	return resolvedDir, nil
}

type cacheFileEntry struct {
	path    string
	size    int64
	modTime time.Time
}

// listRegularCacheFiles returns direct regular, non-symlink files in dir.
// Subdirectories and symlinks are ignored.
func listRegularCacheFiles(dir string) ([]cacheFileEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var files []cacheFileEntry
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		files = append(files, cacheFileEntry{
			path:    p,
			size:    fi.Size(),
			modTime: fi.ModTime(),
		})
	}
	return files, nil
}

// pruneInlineCache removes regular files directly inside dir that are older
// than maxAge (when maxAge > 0), then removes oldest remaining files until the
// total size is at most maxBytes (when maxBytes > 0).
func pruneInlineCache(dir string, maxBytes int64, maxAge time.Duration, now time.Time, protected ...string) (int, int64, error) {
	resolved, err := isDedicatedCacheDir(dir, protected...)
	if err != nil {
		return 0, 0, err
	}
	files, err := listRegularCacheFiles(resolved)
	if err != nil || len(files) == 0 {
		return 0, 0, err
	}

	removed := 0
	var freed int64
	var kept []cacheFileEntry
	var totalBytes int64

	for _, f := range files {
		if maxAge > 0 && now.Sub(f.modTime) > maxAge {
			if err := os.Remove(f.path); err == nil {
				removed++
				freed += f.size
				continue
			}
		}
		kept = append(kept, f)
		totalBytes += f.size
	}

	if maxBytes > 0 && totalBytes > maxBytes {
		sort.Slice(kept, func(i, j int) bool {
			if kept[i].modTime.Equal(kept[j].modTime) {
				return kept[i].path < kept[j].path
			}
			return kept[i].modTime.Before(kept[j].modTime)
		})
		for _, f := range kept {
			if totalBytes <= maxBytes {
				break
			}
			if err := os.Remove(f.path); err == nil {
				removed++
				freed += f.size
				totalBytes -= f.size
			}
		}
	}

	return removed, freed, nil
}

// clearInlineCache removes all regular, non-symlink files directly inside dir
// after verifying dir is a dedicated cache folder.
func clearInlineCache(dir string, protected ...string) (int, int64, error) {
	resolved, err := isDedicatedCacheDir(dir, protected...)
	if err != nil {
		return 0, 0, err
	}
	files, err := listRegularCacheFiles(resolved)
	if err != nil || len(files) == 0 {
		return 0, 0, err
	}
	removed := 0
	var freed int64
	for _, f := range files {
		if err := os.Remove(f.path); err == nil {
			removed++
			freed += f.size
		}
	}
	return removed, freed, nil
}

// pruneConfiguredInlineCache runs startup pruning using the active config.
func pruneConfiguredInlineCache() {
	g := config.Config.General
	if g.InlineCacheMaxMB <= 0 && g.InlineCacheMaxDays <= 0 {
		return
	}
	var maxBytes int64
	if g.InlineCacheMaxMB > 0 {
		maxBytes = int64(g.InlineCacheMaxMB) * 1024 * 1024
	}
	var maxAge time.Duration
	if g.InlineCacheMaxDays > 0 {
		maxAge = time.Duration(g.InlineCacheMaxDays) * 24 * time.Hour
	}
	_, _, _ = pruneInlineCache(
		g.InlineCachePath,
		maxBytes,
		maxAge,
		time.Now(),
		g.DownloadPath,
		g.PreviewPath,
		config.GetHomeDir(),
	)
}

// formatByteSize formats a byte count into a compact human-readable label.
func formatByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
