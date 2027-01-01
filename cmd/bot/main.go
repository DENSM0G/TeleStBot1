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

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[TeleStBot1] ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	client, err := tg.NewClient(cfg.BotToken, cfg.ProxyURL)
	if err != nil {
		log.Fatalf("telegram client init error: %v", err)
	}
	conv := converter.New(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	offset, err := client.DropPendingUpdates(ctx)
	if err != nil {
		log.Printf("warning: failed to drop pending updates: %v", err)
	}

	// Process one sticker pack at a time to keep CPU/RAM footprint predictable
	packSem := make(chan struct{}, 1)
	var wg sync.WaitGroup

	log.Printf("bot started (merge_archives=%v, max_archive=%dMB, render_size=%d, concurrency=%d)",
		cfg.MergeArchives, cfg.MaxArchiveMB, cfg.RenderSize, cfg.Concurrency)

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
			if u.Message == nil {
				continue
			}

			msg := u.Message
			if msg.From == nil || !cfg.IsUserAllowed(msg.From.ID) {
				continue
			}

			text := strings.TrimSpace(msg.Text)
			if strings.HasPrefix(text, "/start") || strings.HasPrefix(text, "/help") {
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

			wg.Add(1)
			go func(chatID int64, setName string) {
				defer wg.Done()
				select {
				case packSem <- struct{}{}:
					defer func() { <-packSem }()
				case <-ctx.Done():
					return
				}
				handlePack(ctx, cfg, client, conv, chatID, setName)
			}(msg.Chat.ID, packName)
		}
	}

	log.Println("shutting down, waiting for active tasks...")
	wg.Wait()
	log.Println("stopped cleanly")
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
	chatID int64,
	setName string,
) {
	statusMsg, err := client.SendMessage(ctx, chatID, fmt.Sprintf("Fetching sticker pack %s...", setName))
	if err != nil {
		log.Printf("send status error: %v", err)
		return
	}
	updateStatus := func(text string) {
		if err := client.EditMessageText(ctx, chatID, statusMsg.MessageID, text); err != nil {
			if !strings.Contains(err.Error(), "message is not modified") {
				log.Printf("edit status error: %v", err)
			}
		}
	}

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
	updateStatus(fmt.Sprintf("Pack "%s" (%d items) — starting conversion...", set.Title, total))

	var doneCount atomic.Int64
	var failedCount atomic.Int64

	type job struct {
		idx     int
		sticker tg.Sticker
	}
	jobs := make(chan job)
	var workers sync.WaitGroup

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
					updateStatus(fmt.Sprintf("Pack "%s": processed %d / %d...", set.Title, cur, total))
				}
			}
		}
	}()

	for w := 0; w < cfg.Concurrency; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := processOne(ctx, client, conv, j.idx, j.sticker, srcDir, outDir, scratchDir); err != nil {
					log.Printf("pack=%s sticker=%03d error: %v", set.Name, j.idx, err)
					failedCount.Add(1)
				}
				doneCount.Add(1)
			}
		}()
	}

enqueueLoop:
	for i, st := range set.Stickers {
		select {
		case jobs <- job{idx: i + 1, sticker: st}:
		case <-ctx.Done():
			break enqueueLoop
		}
	}
	close(jobs)
	workers.Wait()
	close(progressDone)

	if ctx.Err() != nil {
		return
	}

	updateStatus(fmt.Sprintf("Pack "%s": building ZIP archive(s)...", set.Title))

	packPrefix := packer.SanitizePackName(set.Title, set.Name, cfg.PackNameMaxLen)
	archives, err := packer.BuildArchives(outDir, archiveDir, packPrefix, cfg.MaxArchiveBytes(), cfg.MergeArchives)
	if err != nil {
		updateStatus(fmt.Sprintf("Archive build error: %v", err))
		return
	}

	updateStatus(fmt.Sprintf("Pack "%s": uploading %d archive(s)...", set.Title, len(archives)))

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
		updateStatus(fmt.Sprintf("Done! "%s" sent (%d archive(s), %d/%d items failed).",
			set.Title, len(archives), failed, total))
	} else {
		updateStatus(fmt.Sprintf("Done! "%s" (%d items) sent in %d archive(s).",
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

	return conv.ProcessSticker(ctx, idx, kind, srcPath, outDir, scratchDir)
}
