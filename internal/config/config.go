package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Formats struct {
	Original bool
	PNG      bool
	APNG     bool
	WebP     bool
	GIF50    bool
	GIF30    bool
	GIF15    bool
	WebMVP9  bool
	WebMAV1  bool
	MP4      bool
}

func (f Formats) AnyEnabled() bool {
	return f.Original || f.PNG || f.APNG || f.WebP ||
		f.GIF50 || f.GIF30 || f.GIF15 ||
		f.WebMVP9 || f.WebMAV1 || f.MP4
}

type Config struct {
	BotToken           string
	AllowedUsers       map[int64]struct{}
	AdminUsers         map[int64]struct{}
	ProxyURL           string
	Formats            Formats
	MergeArchives      bool
	MaxArchiveMB       int
	PackNameMaxLen     int
	RenderSize         int
	PreviewFrame       string // "first" | "middle"
	MP4BgColor         string // hex RRGGBB
	Concurrency        int
	FFmpegThreads      int
	TurboConcurrency   int
	TurboFFmpegThreads int
	TurboMaxMinutes    int
	TurboFastPreset    bool
	Tgs2RawBin         string
	FFmpegBin          string
	FFprobeBin         string
}

func Load() (*Config, error) {
	loadDotEnv(".env")

	token := strings.TrimSpace(os.Getenv("BOT_TOKEN"))
	if token == "" {
		return nil, errors.New("BOT_TOKEN is required")
	}

	allowed, err := parseIDSet(os.Getenv("ALLOWED_USERS"))
	if err != nil {
		return nil, fmt.Errorf("invalid ALLOWED_USERS: %w", err)
	}

	admins, err := parseIDSet(os.Getenv("ADMIN_USERS"))
	if err != nil {
		return nil, fmt.Errorf("invalid ADMIN_USERS: %w", err)
	}

	cfg := &Config{
		BotToken:     token,
		AllowedUsers: allowed,
		AdminUsers:   admins,
		ProxyURL:     strings.TrimSpace(os.Getenv("PROXY_URL")),
		Formats: Formats{
			Original: envBool("FORMAT_ORIGINAL", false),
			PNG:      envBool("FORMAT_PNG", true),
			APNG:     envBool("FORMAT_APNG", false),
			WebP:     envBool("FORMAT_WEBP", true),
			GIF50:    envBool("FORMAT_GIF_50FPS", false),
			GIF30:    envBool("FORMAT_GIF_30FPS", true),
			GIF15:    envBool("FORMAT_GIF_15FPS", false),
			WebMVP9:  envBool("FORMAT_WEBM_VP9", true),
			WebMAV1:  envBool("FORMAT_WEBM_AV1", false),
			MP4:      envBool("FORMAT_MP4", false),
		},
		MergeArchives:      envBool("MERGE_ARCHIVES", false),
		MaxArchiveMB:       envInt("MAX_ARCHIVE_MB", 45, 5, 49),
		PackNameMaxLen:     envInt("PACK_NAME_MAX_LEN", 50, 5, 120),
		RenderSize:         envInt("RENDER_SIZE", 512, 64, 2048),
		PreviewFrame:       strings.ToLower(envString("PREVIEW_FRAME", "first")),
		MP4BgColor:         strings.TrimPrefix(strings.TrimSpace(envString("MP4_BG_COLOR", "000000")), "#"),
		Concurrency:        envInt("CONCURRENCY", 1, 1, 16),
		FFmpegThreads:      envInt("FFMPEG_THREADS", 2, 1, 16),
		TurboConcurrency:   envInt("TURBO_CONCURRENCY", 4, 1, 32),
		TurboFFmpegThreads: envInt("TURBO_FFMPEG_THREADS", 2, 1, 16),
		TurboMaxMinutes:    envInt("TURBO_MAX_MINUTES", 60, 1, 1440),
		TurboFastPreset:    envBool("TURBO_FAST_PRESET", false),
		Tgs2RawBin:         envString("TGS2RAW_BIN", "tgs2raw"),
		FFmpegBin:          envString("FFMPEG_BIN", "ffmpeg"),
		FFprobeBin:         envString("FFPROBE_BIN", "ffprobe"),
	}

	if cfg.TurboConcurrency < cfg.Concurrency {
		cfg.TurboConcurrency = cfg.Concurrency
	}

	if !cfg.Formats.AnyEnabled() {
		return nil, errors.New("at least one FORMAT_* option must be enabled (set to 1)")
	}
	if cfg.PreviewFrame != "first" && cfg.PreviewFrame != "middle" {
		return nil, fmt.Errorf("invalid PREVIEW_FRAME %q (expected first or middle)", cfg.PreviewFrame)
	}
	if len(cfg.MP4BgColor) != 6 {
		return nil, fmt.Errorf("invalid MP4_BG_COLOR %q (expected 6 hex chars, e.g. 000000)", cfg.MP4BgColor)
	}

	return cfg, nil
}

func (c *Config) IsAdmin(userID int64) bool {
	_, ok := c.AdminUsers[userID]
	return ok
}

func (c *Config) IsUserAllowed(userID int64) bool {
	if c.IsAdmin(userID) {
		return true
	}
	if len(c.AllowedUsers) == 0 {
		return true
	}
	_, ok := c.AllowedUsers[userID]
	return ok
}

func (c *Config) MaxArchiveBytes() int64 {
	return int64(c.MaxArchiveMB) * 1024 * 1024
}

// loadDotEnv reads a local .env file if present without overwriting existing OS environment variables.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if idx := strings.Index(v, " #"); idx >= 0 {
			v = v[:idx]
		}
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

func envString(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	switch v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func envInt(key string, def, minVal, maxVal int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	if n < minVal {
		return minVal
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func parseIDSet(raw string) (map[int64]struct{}, error) {
	res := make(map[int64]struct{})
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return res, nil
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, err
		}
		res[id] = struct{}{}
	}
	return res, nil
}
