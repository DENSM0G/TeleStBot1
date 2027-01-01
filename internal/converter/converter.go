package converter

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"telestbot1/internal/config"
)

type SourceKind int

const (
	KindStaticWebP SourceKind = iota
	KindAnimatedTGS
	KindVideoWebM
)

type RuntimeOpts struct {
	FFmpegThreads int
	FastPreset    bool
}

type Converter struct {
	cfg *config.Config
}

func New(cfg *config.Config) *Converter {
	return &Converter{cfg: cfg}
}

func (c *Converter) ProcessSticker(
	ctx context.Context,
	index int,
	kind SourceKind,
	srcPath string,
	outRoot string,
	scratchDir string,
	opts RuntimeOpts,
) error {
	if opts.FFmpegThreads <= 0 {
		opts.FFmpegThreads = c.cfg.FFmpegThreads
	}

	num := fmt.Sprintf("%03d", index)

	if c.cfg.Formats.Original {
		ext := filepath.Ext(srcPath)
		dst := filepath.Join(outRoot, "original", fmt.Sprintf("%s_original%s", num, ext))
		if err := copyFile(srcPath, dst); err != nil {
			return fmt.Errorf("copy original: %w", err)
		}
	}

	switch kind {
	case KindStaticWebP:
		return c.processStaticWebP(ctx, num, srcPath, outRoot, opts)
	case KindAnimatedTGS:
		return c.processTGS(ctx, num, srcPath, outRoot, scratchDir, opts)
	case KindVideoWebM:
		return c.processWebM(ctx, num, srcPath, outRoot, opts)
	default:
		return fmt.Errorf("unsupported source kind: %d", kind)
	}
}

func (c *Converter) processStaticWebP(ctx context.Context, num, srcPath, outRoot string, opts RuntimeOpts) error {
	if c.cfg.Formats.WebP {
		dst := filepath.Join(outRoot, "webp", fmt.Sprintf("%s_webp.webp", num))
		if err := copyFile(srcPath, dst); err != nil {
			return fmt.Errorf("copy static webp: %w", err)
		}
	}
	if c.cfg.Formats.PNG {
		dst := filepath.Join(outRoot, "png", fmt.Sprintf("%s.png", num))
		if err := ensureParent(dst); err != nil {
			return err
		}
		err := c.runFFmpeg(ctx, opts,
			"-i", srcPath,
			"-frames:v", "1",
			dst,
		)
		if err != nil {
			return fmt.Errorf("static webp to png: %w", err)
		}
	}
	return nil
}

func (c *Converter) processTGS(ctx context.Context, num, srcPath, outRoot, scratchDir string, opts RuntimeOpts) error {
	f := c.cfg.Formats
	need60 := f.WebP || f.WebMVP9 || f.WebMAV1 || f.APNG || f.MP4
	need30Or15 := f.GIF30 || f.GIF15
	needMainPass := need60 || need30Or15 || (f.PNG && !f.GIF50)

	webpComp := "4"
	x264Preset := "medium"
	if opts.FastPreset {
		webpComp = "1"
		x264Preset = "veryfast"
	}

	var mainRawPath string
	var mainFPS int
	var mainFrames int

	if needMainPass {
		if need60 {
			mainFPS = 60
		} else if need30Or15 {
			mainFPS = 30
		} else {
			mainFPS = 60
		}

		mainRawPath = filepath.Join(scratchDir, fmt.Sprintf("%s_%dfps.rgba", num, mainFPS))
		defer os.Remove(mainRawPath)

		var err error
		mainFrames, err = c.renderTGS(ctx, srcPath, mainRawPath, mainFPS)
		if err != nil {
			return err
		}

		if f.PNG {
			dst := filepath.Join(outRoot, "png", fmt.Sprintf("%s_preview.png", num))
			if err := c.extractRawPreviewPNG(mainRawPath, mainFrames, dst); err != nil {
				return fmt.Errorf("tgs preview png: %w", err)
			}
		}

		if f.APNG {
			dst := filepath.Join(outRoot, "apng", fmt.Sprintf("%s_apng.png", num))
			if err := c.encodeFromRaw(ctx, opts, mainRawPath, mainFPS, dst,
				"-f", "apng", "-plays", "0", "-pix_fmt", "rgba",
			); err != nil {
				return fmt.Errorf("tgs to apng: %w", err)
			}
		}

		if f.WebP {
			dst := filepath.Join(outRoot, "webp", fmt.Sprintf("%s_webp.webp", num))
			if err := c.encodeFromRaw(ctx, opts, mainRawPath, mainFPS, dst,
				"-c:v", "libwebp_anim", "-quality", "90", "-compression_level", webpComp, "-loop", "0",
			); err != nil {
				return fmt.Errorf("tgs to webp: %w", err)
			}
		}

		if f.WebMVP9 {
			dst := filepath.Join(outRoot, "webm_vp9", fmt.Sprintf("%s_vp9.webm", num))
			vp9Args := []string{
				"-c:v", "libvpx-vp9", "-pix_fmt", "yuva420p", "-crf", "20", "-b:v", "0",
				"-auto-alt-ref", "0", "-row-mt", "1", "-an",
			}
			if opts.FastPreset {
				vp9Args = append(vp9Args, "-cpu-used", "4")
			}
			if err := c.encodeFromRaw(ctx, opts, mainRawPath, mainFPS, dst, vp9Args...); err != nil {
				return fmt.Errorf("tgs to webm_vp9: %w", err)
			}
		}

		if f.WebMAV1 {
			dst := filepath.Join(outRoot, "webm_av1", fmt.Sprintf("%s_av1.webm", num))
			if err := c.encodeFromRaw(ctx, opts, mainRawPath, mainFPS, dst,
				"-vf", c.solidBgFilter(false),
				"-c:v", "libaom-av1", "-crf", "28", "-b:v", "0", "-cpu-used", "6", "-row-mt", "1", "-an",
			); err != nil {
				return fmt.Errorf("tgs to webm_av1: %w", err)
			}
		}

		if f.MP4 {
			dst := filepath.Join(outRoot, "mp4", fmt.Sprintf("%s_mp4.mp4", num))
			if err := c.encodeFromRaw(ctx, opts, mainRawPath, mainFPS, dst,
				"-vf", c.solidBgFilter(true),
				"-c:v", "libx264", "-crf", "18", "-preset", x264Preset,
				"-pix_fmt", "yuv420p", "-movflags", "+faststart", "-an",
			); err != nil {
				return fmt.Errorf("tgs to mp4: %w", err)
			}
		}

		if f.GIF30 {
			dst := filepath.Join(outRoot, "gif_30fps", fmt.Sprintf("%s_30fps.gif", num))
			if err := c.encodeGIFFromRaw(ctx, opts, mainRawPath, mainFPS, 30, []uint16{3, 3, 4}, dst); err != nil {
				return fmt.Errorf("tgs to gif_30fps: %w", err)
			}
		}

		if f.GIF15 {
			dst := filepath.Join(outRoot, "gif_15fps", fmt.Sprintf("%s_15fps.gif", num))
			if err := c.encodeGIFFromRaw(ctx, opts, mainRawPath, mainFPS, 15, []uint16{6, 7, 7}, dst); err != nil {
				return fmt.Errorf("tgs to gif_15fps: %w", err)
			}
		}
	}

	// Dedicated 50 FPS pass so 60 FPS and 50 FPS are never unevenly resampled
	if f.GIF50 {
		raw50Path := filepath.Join(scratchDir, fmt.Sprintf("%s_50fps.rgba", num))
		defer os.Remove(raw50Path)

		frames50, err := c.renderTGS(ctx, srcPath, raw50Path, 50)
		if err != nil {
			return err
		}

		if f.PNG && !needMainPass {
			dst := filepath.Join(outRoot, "png", fmt.Sprintf("%s_preview.png", num))
			if err := c.extractRawPreviewPNG(raw50Path, frames50, dst); err != nil {
				return fmt.Errorf("tgs preview png (50fps): %w", err)
			}
		}

		dst := filepath.Join(outRoot, "gif_50fps", fmt.Sprintf("%s_50fps.gif", num))
		if err := c.encodeGIFFromRaw(ctx, opts, raw50Path, 50, 50, []uint16{2}, dst); err != nil {
			return fmt.Errorf("tgs to gif_50fps: %w", err)
		}
	}

	return nil
}

func (c *Converter) processWebM(ctx context.Context, num, srcPath, outRoot string, opts RuntimeOpts) error {
	f := c.cfg.Formats

	webpComp := "4"
	x264Preset := "medium"
	if opts.FastPreset {
		webpComp = "1"
		x264Preset = "veryfast"
	}

	// Direct copy without re-encoding
	if f.WebMVP9 {
		dst := filepath.Join(outRoot, "webm_vp9", fmt.Sprintf("%s_vp9.webm", num))
		if err := copyFile(srcPath, dst); err != nil {
			return fmt.Errorf("copy webm_vp9: %w", err)
		}
	}

	if f.PNG {
		dst := filepath.Join(outRoot, "png", fmt.Sprintf("%s_preview.png", num))
		if err := c.extractWebMPreviewPNG(ctx, opts, srcPath, dst); err != nil {
			return fmt.Errorf("webm preview png: %w", err)
		}
	}

	if f.APNG {
		dst := filepath.Join(outRoot, "apng", fmt.Sprintf("%s_apng.png", num))
		if err := c.encodeFromWebM(ctx, opts, srcPath, dst,
			"-f", "apng", "-plays", "0", "-pix_fmt", "rgba", "-an",
		); err != nil {
			return fmt.Errorf("webm to apng: %w", err)
		}
	}

	if f.WebP {
		dst := filepath.Join(outRoot, "webp", fmt.Sprintf("%s_webp.webp", num))
		if err := c.encodeFromWebM(ctx, opts, srcPath, dst,
			"-c:v", "libwebp_anim", "-quality", "90", "-compression_level", webpComp, "-loop", "0", "-an",
		); err != nil {
			return fmt.Errorf("webm to webp: %w", err)
		}
	}

	if f.WebMAV1 {
		dst := filepath.Join(outRoot, "webm_av1", fmt.Sprintf("%s_av1.webm", num))
		if err := c.encodeFromWebM(ctx, opts, srcPath, dst,
			"-vf", c.solidBgFilter(false),
			"-c:v", "libaom-av1", "-crf", "28", "-b:v", "0", "-cpu-used", "6", "-row-mt", "1", "-an",
		); err != nil {
			return fmt.Errorf("webm to webm_av1: %w", err)
		}
	}

	if f.MP4 {
		dst := filepath.Join(outRoot, "mp4", fmt.Sprintf("%s_mp4.mp4", num))
		if err := c.encodeFromWebM(ctx, opts, srcPath, dst,
			"-vf", c.solidBgFilter(true),
			"-c:v", "libx264", "-crf", "18", "-preset", x264Preset,
			"-pix_fmt", "yuv420p", "-movflags", "+faststart", "-an",
		); err != nil {
			return fmt.Errorf("webm to mp4: %w", err)
		}
	}

	if f.GIF50 {
		dst := filepath.Join(outRoot, "gif_50fps", fmt.Sprintf("%s_50fps.gif", num))
		if err := c.encodeGIFFromWebM(ctx, opts, srcPath, 50, []uint16{2}, dst); err != nil {
			return fmt.Errorf("webm to gif_50fps: %w", err)
		}
	}
	if f.GIF30 {
		dst := filepath.Join(outRoot, "gif_30fps", fmt.Sprintf("%s_30fps.gif", num))
		if err := c.encodeGIFFromWebM(ctx, opts, srcPath, 30, []uint16{3, 3, 4}, dst); err != nil {
			return fmt.Errorf("webm to gif_30fps: %w", err)
		}
	}
	if f.GIF15 {
		dst := filepath.Join(outRoot, "gif_15fps", fmt.Sprintf("%s_15fps.gif", num))
		if err := c.encodeGIFFromWebM(ctx, opts, srcPath, 15, []uint16{6, 7, 7}, dst); err != nil {
			return fmt.Errorf("webm to gif_15fps: %w", err)
		}
	}

	return nil
}

func (c *Converter) renderTGS(ctx context.Context, srcPath, rawPath string, fps int) (int, error) {
	cmd := exec.CommandContext(
		ctx,
		c.cfg.Tgs2RawBin,
		srcPath,
		rawPath,
		strconv.Itoa(c.cfg.RenderSize),
		strconv.Itoa(fps),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("tgs2raw failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	n, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("tgs2raw invalid frame count %q", stdout.String())
	}
	return n, nil
}

func (c *Converter) extractRawPreviewPNG(rawPath string, totalFrames int, dstPath string) error {
	if err := ensureParent(dstPath); err != nil {
		return err
	}
	frameIdx := 0
	if c.cfg.PreviewFrame == "middle" && totalFrames > 1 {
		frameIdx = totalFrames / 2
	}

	size := c.cfg.RenderSize
	frameBytes := int64(size) * int64(size) * 4

	f, err := os.Open(rawPath)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.Seek(int64(frameIdx)*frameBytes, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, frameBytes)
	if _, err := io.ReadFull(f, buf); err != nil {
		return err
	}

	img := &image.NRGBA{
		Pix:    buf,
		Stride: size * 4,
		Rect:   image.Rect(0, 0, size, size),
	}

	out, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	defer out.Close()

	enc := png.Encoder{CompressionLevel: png.DefaultCompression}
	return enc.Encode(out, img)
}

func (c *Converter) extractWebMPreviewPNG(ctx context.Context, opts RuntimeOpts, srcPath, dstPath string) error {
	if err := ensureParent(dstPath); err != nil {
		return err
	}
	args := []string{"-c:v", "libvpx-vp9", "-i", srcPath}
	if c.cfg.PreviewFrame == "middle" {
		if dur := c.probeDuration(ctx, srcPath); dur > 0.1 {
			args = []string{"-ss", fmt.Sprintf("%.3f", dur/2.0), "-c:v", "libvpx-vp9", "-i", srcPath}
		}
	}
	args = append(args, "-frames:v", "1", "-pix_fmt", "rgba", dstPath)
	return c.runFFmpeg(ctx, opts, args...)
}

func (c *Converter) probeDuration(ctx context.Context, srcPath string) float64 {
	cmd := exec.CommandContext(
		ctx,
		c.cfg.FFprobeBin,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		srcPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0
	}
	return val
}

func (c *Converter) encodeFromRaw(ctx context.Context, opts RuntimeOpts, rawPath string, srcFPS int, dstPath string, extra ...string) error {
	if err := ensureParent(dstPath); err != nil {
		return err
	}
	sizeStr := fmt.Sprintf("%dx%d", c.cfg.RenderSize, c.cfg.RenderSize)
	args := []string{
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", sizeStr,
		"-r", strconv.Itoa(srcFPS),
		"-i", rawPath,
	}
	args = append(args, extra...)
	args = append(args, dstPath)
	return c.runFFmpeg(ctx, opts, args...)
}

func (c *Converter) encodeFromWebM(ctx context.Context, opts RuntimeOpts, srcPath, dstPath string, extra ...string) error {
	if err := ensureParent(dstPath); err != nil {
		return err
	}
	// Explicitly use libvpx-vp9 decoder to preserve the VP9 alpha channel
	args := []string{"-c:v", "libvpx-vp9", "-i", srcPath}
	args = append(args, extra...)
	args = append(args, dstPath)
	return c.runFFmpeg(ctx, opts, args...)
}

func (c *Converter) encodeGIFFromRaw(ctx context.Context, opts RuntimeOpts, rawPath string, srcFPS, targetFPS int, delays []uint16, dstPath string) error {
	var selectExpr string
	switch {
	case srcFPS == targetFPS:
		selectExpr = fmt.Sprintf("fps=%d", targetFPS)
	case srcFPS%targetFPS == 0:
		step := srcFPS / targetFPS
		selectExpr = fmt.Sprintf("select='not(mod(n,%d))',setpts=N/(%d*TB)", step, targetFPS)
	default:
		selectExpr = fmt.Sprintf("fps=%d", targetFPS)
	}

	fc := fmt.Sprintf(
		"[0:v]%s,split[s0][s1];[s0]palettegen=max_colors=256:reserve_transparent=1:stats_mode=full[p];[s1][p]paletteuse=dither=sierra2_4a:alpha_threshold=128",
		selectExpr,
	)

	if err := c.encodeFromRaw(ctx, opts, rawPath, srcFPS, dstPath,
		"-filter_complex", fc,
		"-loop", "0",
	); err != nil {
		return err
	}
	return patchGIFDelays(dstPath, delays)
}

func (c *Converter) encodeGIFFromWebM(ctx context.Context, opts RuntimeOpts, srcPath string, targetFPS int, delays []uint16, dstPath string) error {
	fc := fmt.Sprintf(
		"[0:v]fps=%d,split[s0][s1];[s0]palettegen=max_colors=256:reserve_transparent=1:stats_mode=full[p];[s1][p]paletteuse=dither=sierra2_4a:alpha_threshold=128",
		targetFPS,
	)
	if err := c.encodeFromWebM(ctx, opts, srcPath, dstPath,
		"-filter_complex", fc,
		"-loop", "0",
		"-an",
	); err != nil {
		return err
	}
	return patchGIFDelays(dstPath, delays)
}

func (c *Converter) solidBgFilter(evenPad bool) string {
	f := fmt.Sprintf(
		"format=rgba,split[fg][bg0];[bg0]drawbox=x=0:y=0:w=iw:h=ih:color=0x%s@1:t=fill[bg];[bg][fg]overlay=shortest=1",
		c.cfg.MP4BgColor,
	)
	if evenPad {
		f += ",pad=ceil(iw/2)*2:ceil(ih/2)*2"
	}
	return f + ",format=yuv420p"
}

func (c *Converter) runFFmpeg(ctx context.Context, opts RuntimeOpts, args ...string) error {
	fullArgs := append([]string{
		"-y",
		"-v", "error",
		"-threads", strconv.Itoa(opts.FFmpegThreads),
	}, args...)

	cmd := exec.CommandContext(ctx, c.cfg.FFmpegBin, fullArgs...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// patchGIFDelays writes exact centisecond delays into GIF89a Graphic Control Extension blocks
// without re-encoding image pixels.
func patchGIFDelays(path string, pattern []uint16) error {
	if len(pattern) == 0 {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) < 13 || (string(data[:6]) != "GIF89a" && string(data[:6]) != "GIF87a") {
		return nil
	}

	pos := 13
	if data[10]&0x80 != 0 {
		gctSize := 3 * (1 << ((data[10] & 0x07) + 1))
		pos += gctSize
	}

	frameIdx := 0
	for pos < len(data) {
		b := data[pos]
		switch b {
		case 0x3B: // Trailer
			return os.WriteFile(path, data, 0o644)
		case 0x21: // Extension
			if pos+2 >= len(data) {
				return nil
			}
			label := data[pos+1]
			pos += 2
			if label == 0xF9 && pos+6 <= len(data) && data[pos] == 4 {
				delay := pattern[frameIdx%len(pattern)]
				binary.LittleEndian.PutUint16(data[pos+2:pos+4], delay)
				frameIdx++
			}
			for pos < len(data) {
				sz := int(data[pos])
				pos++
				if sz == 0 {
					break
				}
				pos += sz
			}
		case 0x2C: // Image Descriptor
			if pos+10 >= len(data) {
				return nil
			}
			packed := data[pos+9]
			pos += 10
			if packed&0x80 != 0 {
				lctSize := 3 * (1 << ((packed & 0x07) + 1))
				pos += lctSize
			}
			if pos >= len(data) {
				return nil
			}
			pos++ // LZW minimum code size
			for pos < len(data) {
				sz := int(data[pos])
				pos++
				if sz == 0 {
					break
				}
				pos += sz
			}
		default:
			return nil
		}
	}

	return os.WriteFile(path, data, 0o644)
}

func ensureParent(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o755)
}

func copyFile(src, dst string) error {
	if err := ensureParent(dst); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
