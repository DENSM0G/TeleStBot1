package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"telestbot1/internal/config"
	"telestbot1/internal/converter"
	"telestbot1/internal/packer"
	"telestbot1/internal/tg"
)

var (
	reAddLink = regexp.MustCompile(`(?i)(?:https?://)?(?:t\.me|telegram\.me)/(?:addstickers|addemoji)/([a-zA-Z0-9_]+)`)
	reSetName = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)
)

type packTask struct {
	chatID    int64
	setName   string
	statusID  int64
}

// turboController manages dynamic worker concurrency and ffmpeg runtime parameters.
// Activating turbo mode immediately unblocks waiting workers even mid-pack.
type turboController struct {
	mu           sync.Mutex
	cond         *sync.Cond
	baseConc     int
	turboConc    int
	baseThreads  int
	turboThreads int
	fastPreset   bool
	until        time.Time
	active       int
}

func newTurboController(cfg *config.Config) *turboController {
	tc := &turboController{
		baseConc:     cfg.Concurrency,
		turboConc:    cfg.TurboConcurrency,
		baseThreads:  cfg.FFmpegThreads,
		turboThreads: cfg.TurboFFmpegThreads,
		fastPreset:   cfg.TurboFastPreset,
	}
	tc.cond = sync.NewCond(&tc.mu)
	return tc
}

func (tc *turboController) isTurboLocked() bool {
	return !tc.until.IsZero() && time.Now().Before(tc.until)
}

func (tc *turboController) limitLocked() int {
	if tc.isTurboLocked() {
		return tc.turboConc
	}
	return tc.baseConc
}

func (tc *turboController) Enable(d time.Duration) {
	tc.mu.Lock()
	tc.until = time.Now().Add(d)
	tc.cond.Broadcast()
	tc.mu.Unlock()
}

func (tc *turboController) Disable() {
	tc.mu.Lock()
	tc.until = time.Time{}
	tc.cond.Broadcast()
	tc.mu.Unlock()
}

func (tc *turboController) Status() (active bool, remaining time.Duration) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.isTurboLocked() {
		return true, time.Until(tc.until)
	}
	return false, 0
}

func (tc *turboController) Acquire(ctx context.Context) (converter.RuntimeOpts, error) {
	stop := context.AfterFunc(ctx, func() {
		tc.mu.Lock()
		tc.cond.Broadcast()
		tc.mu.Unlock()
	})
	defer stop()

	tc.mu.Lock()
	defer tc.mu.Unlock()

	for tc.active >= tc.limitLocked() {
		if ctx.Err() != nil {
			return converter.RuntimeOpts{}, ctx.Err()
		}
		tc.cond.Wait()
	}
	if ctx.Err() != nil {
		return converter.RuntimeOpts{}, ctx.Err()
	}

	tc.active++
	if tc.isTurboLocked() {
		return converter.RuntimeOpts{
			FFmpegThreads: tc.turboThreads,
			FastPreset:    tc.fastPreset,
		}, nil
	}
	return converter.RuntimeOpts{
		FFmpegThreads: tc.baseThreads,
		FastPreset:    false,
	}, nil
}

func (tc *turboController) Release() {
	tc.mu.Lock()
	if tc.active > 0 {
		tc.active--
	}
	tc.cond.Signal()
	tc.mu.Unlock()
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[TeleStBot1] ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	cleanupStaleTempDirs()

	client, err := tg.NewClient(cfg.BotToken, cfg.ProxyURL)
	if err != nil {
		log.Fatalf("telegram client init error: %v", err)
	}
	conv := converter.New(cfg)
	turbo := newTurboController(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	offset, err := client.DropPendingUpdates(ctx)
	if err != nil {
		log.Printf("warning: failed to drop pending updates: %v", err)
	}

	packQueue := make(chan packTask, 128)
	var pendingCount atomic.Int64
	var queueWg sync.WaitGroup

	queueWg.Add(1)
	go func() {
		defer queueWg.Done()
		for task := range packQueue {
			if ctx.Err() != nil {
				pendingCount.Add(-1)
				continue
			}
			handlePack(ctx, cfg, client, conv, turbo, task)
			pendingCount.Add(-1)
		}
	}()

	log.Printf("bot started (tmp=%s, merge_archives=%v, max_archive=%dMB, render_size=%d, concurrency=%d, turbo=%d, admins=%d)",
		os.TempDir(), cfg.MergeArchives, cfg.MaxArchiveMB, cfg.RenderSize, cfg.Concurrency, cfg.TurboConcurrency, len(cfg.AdminUsers))

	for {
		if ctx.Err() != nil {
			break
		}

		updates, err := client.GetUpdates(ctx, offset, 45)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("getUpdates error: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message == nil || u.Message.From == nil {
				continue
			}

			msg := u.Message
			userID := msg.From.ID
			text := strings.TrimSpace(msg.Text)

			// /id is always logged so admins can easily look up IDs in journalctl
			if strings.HasPrefix(strings.ToLower(text), "/id") {
				log.Printf("/id requested by user_id=%d username=@%s", userID, msg.From.Username)
				if cfg.IsUserAllowed(userID) {
					_, _ = client.SendMessage(ctx, msg.Chat.ID, fmt.Sprintf("Your Telegram ID: %d", userID))
				}
				continue
			}

			if !cfg.IsUserAllowed(userID) {
				log.Printf("ignored message from unauthorized user_id=%d username=@%s", userID, msg.From.Username)
				continue
			}

			// Hidden admin-only turbo mode trigger (processed immediately, bypassing pack queue)
			if cfg.IsAdmin(userID) && handleTurboCommand(ctx, cfg, client, turbo, msg.Chat.ID, text) {
				continue
			}

			if strings.HasPrefix(strings.ToLower(text), "/start") || strings.HasPrefix(strings.ToLower(text), "/help") {
				_, _ = client.SendMessage(ctx, msg.Chat.ID,
					"Send a sticker pack link (t.me/addstickers/..., t.me/addemoji/...) or forward any sticker from the pack — I will convert and send back ZIP archive(s).")
				continue
			}

			packName, ok := extractPackName(msg)
			if !ok {
				_, _ = client.SendMessage(ctx, msg.Chat.ID,
					"Could not detect a sticker pack. Send a link like https://t.me/addstickers/<name> or send a sticker directly.")
				continue
			}

			pos := pendingCount.Add(1)
			var initText string
			if pos == 1 {
				initText = fmt.Sprintf("Fetching sticker pack %s...", packName)
			} else {
				initText = fmt.Sprintf("Pack %s added to queue (position #%d). I will start automatically once previous packs finish.", packName, pos)
			}

			statusMsg, err := client.SendMessage(ctx, msg.Chat.ID, initText)
			if err != nil {
				pendingCount.Add(-1)
				log.Printf("send status error: %v", err)
				continue
			}

			select {
			case packQueue <- packTask{
				chatID:   msg.Chat.ID,
				setName:  packName,
				statusID: statusMsg.MessageID,
			}:
			default:
				pendingCount.Add(-1)
				_ = client.EditMessageText(ctx, msg.Chat.ID, statusMsg.MessageID, "Queue is currently full, please try again later.")
			}
		}
	}

	log.Println("shutting down, waiting for active tasks...")
	close(packQueue)
	queueWg.Wait()
	log.Println("stopped cleanly")
}

func handleTurboCommand(
	ctx context.Context,
	cfg *config.Config,
	client *tg.Client,
	turbo *turboController,
	chatID int64,
	text string,
) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}

	cmd := strings.TrimPrefix(strings.ToLower(fields[0]), "/")
	switch cmd {
	case "быстрее", "faster", "turbo":
	default:
		return false
	}

	if len(fields) == 1 {
		active, rem := turbo.Status()
		if active {
			_, _ = client.SendMessage(ctx, chatID, fmt.Sprintf(
				"Turbo mode is ACTIVE (%s left; concurrency=%d, ffmpeg_threads=%d, fast_preset=%v).",
				rem.Round(time.Second), cfg.TurboConcurrency, cfg.TurboFFmpegThreads, cfg.TurboFastPreset))
		} else {
			_, _ = client.SendMessage(ctx, chatID, fmt.Sprintf(
				"Turbo mode is OFF (normal: concurrency=%d, ffmpeg_threads=%d). Usage: faster <minutes> or faster 0.",
				cfg.Concurrency, cfg.FFmpegThreads))
		}
		return true
	}

	arg := strings.ToLower(fields[1])
	if arg == "0" || arg == "off" || arg == "stop" || arg == "стоп" {
		turbo.Disable()
		log.Printf("turbo mode disabled by admin")
		_, _ = client.SendMessage(ctx, chatID, fmt.Sprintf(
			"Turbo mode disabled. Back to normal mode (concurrency=%d, ffmpeg_threads=%d).",
			cfg.Concurrency, cfg.FFmpegThreads))
		return true
	}

	mins, err := strconv.Atoi(arg)
	if err != nil || mins < 0 {
		_, _ = client.SendMessage(ctx, chatID, "Usage: faster <minutes> (e.g. faster 15) or faster 0 to turn off.")
		return true
	}
	if mins > cfg.TurboMaxMinutes {
		mins = cfg.TurboMaxMinutes
	}

	turbo.Enable(time.Duration(mins) * time.Minute)
	log.Printf("turbo mode enabled for %d min (concurrency=%d, ffmpeg_threads=%d, fast_preset=%v)",
		mins, cfg.TurboConcurrency, cfg.TurboFFmpegThreads, cfg.TurboFastPreset)
	_, _ = client.SendMessage(ctx, chatID, fmt.Sprintf(
		"Turbo mode enabled for %d min (concurrency=%d, ffmpeg_threads=%d, fast_preset=%v).",
		mins, cfg.TurboConcurrency, cfg.TurboFFmpegThreads, cfg.TurboFastPreset))
	return true
}

func cleanupStaleTempDirs() {
	tmpDir := os.TempDir()
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "telestbot1-") {
			_ = os.RemoveAll(filepath.Join(tmpDir, e.Name()))
		}
	}
}

func extractPackName(msg *tg.Message) (string, bool) {
	if msg.Sticker != nil && reSetName.MatchString(msg.Sticker.SetName) {
		return msg.Sticker.SetName, true
	}

	raw := strings.TrimSpace(msg.Text)
	if raw == "" {
		raw = strings.TrimSpace(msg.Caption)
	}
	if raw == "" {
		return "", false
	}

	if m := reAddLink.FindStringSubmatch(raw); len(m) == 2 {
		return m[1], true
	}

	for _, token := range strings.Fields(raw) {
		lower := strings.ToLower(token)
		if strings.HasPrefix(lower, "tg://addstickers") || strings.HasPrefix(lower, "tg://addemoji") {
			if u, err := url.Parse(token); err == nil {
				name := u.Query().Get("set")
				if reSetName.MatchString(name) {
					return name, true
				}
			}
		}
	}

	return "", false
}

func handlePack(
	ctx context.Context,
	cfg *config.Config,
	client *tg.Client,
	conv *converter.Converter,
	turbo *turboController,
	task packTask,
) {
	chatID := task.chatID
	setName := task.setName

	updateStatus := func(text string) {
		if err := client.EditMessageText(ctx, chatID, task.statusID, text); err != nil {
			if !strings.Contains(err.Error(), "message is not modified") {
				log.Printf("edit status error: %v", err)
			}
		}
	}

	updateStatus(fmt.Sprintf("Fetching sticker pack %s...", setName))

	set, err := client.GetStickerSet(ctx, setName)
	if err != nil {
		updateStatus(fmt.Sprintf("Error: failed to fetch pack %s (%v)", setName, err))
		return
	}
	if len(set.Stickers) == 0 {
		updateStatus("Sticker pack is empty.")
		return
	}

	workDir, err := os.MkdirTemp("", "telestbot1-*")
	if err != nil {
		updateStatus("Internal error: failed to create temporary directory.")
		return
	}
	defer os.RemoveAll(workDir)

	srcDir := filepath.Join(workDir, "src")
	outDir := filepath.Join(workDir, "out")
	scratchDir := filepath.Join(workDir, "scratch")
	archiveDir := filepath.Join(workDir, "archives")
	for _, d := range []string{srcDir, outDir, scratchDir, archiveDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			updateStatus("Internal error while preparing working directories.")
			return
		}
	}

	total := len(set.Stickers)
	updateStatus(fmt.Sprintf("Pack %q (%d items) — starting conversion...", set.Title, total))

	var doneCount atomic.Int64
	var failedCount atomic.Int64

	progressDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		var lastReported int64 = -1
		for {
			select {
			case <-progressDone:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				cur := doneCount.Load()
				if cur != lastReported {
					lastReported = cur
					modeTag := ""
					if active, _ := turbo.Status(); active {
						modeTag = " [TURBO]"
					}
					updateStatus(fmt.Sprintf("Pack %q: processed %d / %d...%s", set.Title, cur, total, modeTag))
				}
			}
		}
	}()

	var workers sync.WaitGroup
	for i, st := range set.Stickers {
		opts, err := turbo.Acquire(ctx)
		if err != nil {
			break
		}

		workers.Add(1)
		go func(idx int, sticker tg.Sticker, runOpts converter.RuntimeOpts) {
			defer workers.Done()
			defer turbo.Release()

			if err := processOne(ctx, client, conv, idx, sticker, srcDir, outDir, scratchDir, runOpts); err != nil {
				log.Printf("pack=%s sticker=%03d error: %v", set.Name, idx, err)
				failedCount.Add(1)
			}
			doneCount.Add(1)
		}(i+1, st, opts)
	}
	workers.Wait()
	close(progressDone)

	if ctx.Err() != nil {
		return
	}

	updateStatus(fmt.Sprintf("Pack %q: building ZIP archive(s)...", set.Title))

	packPrefix := packer.SanitizePackName(set.Title, set.Name, cfg.PackNameMaxLen)
	archives, err := packer.BuildArchives(outDir, archiveDir, packPrefix, cfg.MaxArchiveBytes(), cfg.MergeArchives)
	if err != nil {
		updateStatus(fmt.Sprintf("Archive build error: %v", err))
		return
	}

	updateStatus(fmt.Sprintf("Pack %q: uploading %d archive(s)...", set.Title, len(archives)))

	for i, ar := range archives {
		caption := fmt.Sprintf("%s (%d/%d)", set.Title, i+1, len(archives))
		if err := client.SendDocument(ctx, chatID, ar.Path, ar.UploadName, caption); err != nil {
			log.Printf("sendDocument %s error: %v", ar.UploadName, err)
			updateStatus(fmt.Sprintf("Upload error for %s: %v", ar.UploadName, err))
			return
		}
	}

	failed := failedCount.Load()
	if failed > 0 {
		updateStatus(fmt.Sprintf("Done! %q sent (%d archive(s), %d/%d items failed).",
			set.Title, len(archives), failed, total))
	} else {
		updateStatus(fmt.Sprintf("Done! %q (%d items) sent in %d archive(s).",
			set.Title, total, len(archives)))
	}
}

func processOne(
	ctx context.Context,
	client *tg.Client,
	conv *converter.Converter,
	idx int,
	st tg.Sticker,
	srcDir, outDir, scratchDir string,
	opts converter.RuntimeOpts,
) error {
	fi, err := client.GetFile(ctx, st.FileID)
	if err != nil {
		return fmt.Errorf("getFile: %w", err)
	}
	if fi.FilePath == "" {
		return errors.New("empty file_path from telegram")
	}

	var kind converter.SourceKind
	var ext string
	switch {
	case st.IsAnimated:
		kind = converter.KindAnimatedTGS
		ext = ".tgs"
	case st.IsVideo:
		kind = converter.KindVideoWebM
		ext = ".webm"
	default:
		kind = converter.KindStaticWebP
		ext = ".webp"
	}

	srcPath := filepath.Join(srcDir, fmt.Sprintf("%03d%s", idx, ext))
	defer os.Remove(srcPath)

	if err := client.DownloadFile(ctx, fi.FilePath, srcPath); err != nil {
		return fmt.Errorf("download: %w", err)
	}

	return conv.ProcessSticker(ctx, idx, kind, srcPath, outDir, scratchDir, opts)
}
