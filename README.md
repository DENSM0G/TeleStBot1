# TeleStBot1

A lightweight, stateless Telegram bot written in Go (zero third-party Go dependencies) that downloads any Telegram sticker or custom emoji pack and sends back ready-to-use media files packed into ZIP archives.

Designed for minimal idle footprint (~10–20 MB RAM) inside a Proxmox LXC container, Docker container, or standalone Linux host, using Telegram Bot API Long Polling (no public IP, webhook, domain, or database required).

## Features

- **Zero external Go dependencies**: Built strictly on the Go standard library (`net/http`, `archive/zip`, `image/png`, `encoding/json`).
- **Full sticker format coverage**:
  - Static stickers (`.webp`)
  - Animated vector stickers (`.tgs` / gzipped Lottie), rendered natively via `rlottie` with clean straight-alpha output
  - Video stickers (`.webm` VP9 + alpha)
  - Custom emoji sets (`t.me/addemoji/...`)
- **Multiple input methods**:
  - `https://t.me/addstickers/<name>` / `https://telegram.me/addstickers/<name>`
  - `https://t.me/addemoji/<name>`
  - `tg://addstickers?set=<name>`
  - Sending or forwarding any sticker directly to the bot
- **Quality-first conversion pipeline**:
  - Native resolution rendering (`RENDER_SIZE=512` by default, never silently downscaled).
  - Separate `rlottie` render passes for incompatible frame rates (`60`/`30` FPS vs. `50` FPS) to avoid frame-pacing judder.
  - Exact GIF89a centisecond frame delays patched directly into Graphic Control Extensions (`2` cs for 50 FPS, `3,3,4` cs for 30 FPS, `6,7,7` cs for 15 FPS) with full-palette `palettegen` + `paletteuse`.
  - Lossless stream copy for input `.webm` → `webm_vp9` and static `.webp` → `webp`.
  - ZIP archives built in `Store` mode (no redundant recompression of already compressed media).
- **Smart archive packing & splitting**:
  - Output archives are named after the pack's display title (sanitized, capped at 50 characters) plus the exact list of included format folders.
  - Respects Telegram's ~50 MB Bot API upload limit (`MAX_ARCHIVE_MB=45` by default), splitting large folders into `_part1`, `_part2`, etc.
  - Supports both family-grouped archives (`MERGE_ARCHIVES=0`) and minimum-count merged archives (`MERGE_ARCHIVES=1`).
- **VPN / Proxy friendly**: No built-in VPN; relies on host/container routing, with optional `PROXY_URL` or standard `HTTP_PROXY`/`HTTPS_PROXY` support.

---

## Output Structure

Files inside each enabled format folder share the same sequential numbering (`001`–`NNN`) matching the original sticker pack order:

```text
<PackDisplayName>_<formats>[_partN].zip
├── original/
│   ├── 001_original.tgs
│   └── 002_original.webp
├── png/
│   ├── 001_preview.png      # preview frame for animated/video stickers
│   └── 002.png              # full PNG for static stickers
├── apng/
│   └── 001_apng.png
├── webp/
│   ├── 001_webp.webp
│   └── 002_webp.webp
├── gif_50fps/
│   └── 001_50fps.gif
├── gif_30fps/
│   └── 001_30fps.gif
├── gif_15fps/
│   └── 001_15fps.gif
├── webm_vp9/
│   └── 001_vp9.webm
├── webm_av1/
│   └── 001_av1.webm
└── mp4/
    └── 001_mp4.mp4
```

Default enabled formats: **`png`**, **`webp`**, **`gif_30fps`**, **`webm_vp9`**.

---

## Configuration

Copy `.env.example` to `.env` and configure the flags (`1` = enabled, `0` = disabled):

| Variable | Default | Description |
| :--- | :--- | :--- |
| `BOT_TOKEN` | *(required)* | Bot token from [@BotFather](https://t.me/BotFather) |
| `ALLOWED_USERS` | *(empty)* | Optional comma-separated Telegram user IDs allowed to use the bot |
| `PROXY_URL` | *(empty)* | Optional HTTP/SOCKS proxy URL |
| `FORMAT_ORIGINAL` | `0` | Include raw `.tgs` / `.webm` / `.webp` files |
| `FORMAT_PNG` | `1` | Static `.webp` → `.png`; animated/video → `*_preview.png` |
| `FORMAT_APNG` | `0` | Animated PNG (lossless RGBA) |
| `FORMAT_WEBP` | `1` | Static (copied) / animated WebP |
| `FORMAT_GIF_50FPS` | `0` | GIF at 50 FPS (2 cs delay per frame) |
| `FORMAT_GIF_30FPS` | `1` | GIF at 30 FPS (3, 3, 4 cs delay cadence) |
| `FORMAT_GIF_15FPS` | `0` | GIF at 15 FPS (every 2nd frame of 30 FPS; 6, 7, 7 cs) |
| `FORMAT_WEBM_VP9` | `1` | WebM VP9 with alpha channel (input `.webm` copied as-is) |
| `FORMAT_WEBM_AV1` | `0` | Experimental WebM AV1 (solid background, slower CPU encoding) |
| `FORMAT_MP4` | `0` | H.264 MP4 on solid background (`MP4_BG_COLOR`) |
| `MERGE_ARCHIVES` | `0` | `0` = group by related format families; `1` = pack into minimum archives |
| `MAX_ARCHIVE_MB` | `45` | Max size per ZIP file before splitting into `_partN` |
| `PACK_NAME_MAX_LEN` | `50` | Maximum characters kept from the pack's display title |
| `RENDER_SIZE` | `512` | Square render dimension in pixels for `.tgs` vector stickers |
| `PREVIEW_FRAME` | `first` | Frame used for `*_preview.png`: `first` or `middle` |
| `MP4_BG_COLOR` | `000000` | Hex fill color (`RRGGBB`) for non-transparent formats (`mp4`, `webm_av1`) |
| `CONCURRENCY` | `1` | Number of stickers converted concurrently |
| `FFMPEG_THREADS` | `2` | Threads per `ffmpeg` process |

---

## Quick Start (Docker / Docker Compose)

```bash
git clone https://github.com/DENSM0G/TeleStBot1.git
cd TeleStBot1
cp .env.example .env
# Edit .env and set BOT_TOKEN
docker compose up -d --build
```

Check logs:

```bash
docker compose logs -f
```

---

## Native Deployment in Proxmox LXC (Debian 12/13)

1. **Install build & runtime dependencies:**
   ```bash
   apt update && apt install -y ffmpeg build-essential cmake ninja-build git ca-certificates zlib1g-dev golang
   ```

2. **Build `rlottie` and `tgs2raw`:**
   ```bash
   git clone --depth 1 https://github.com/Samsung/rlottie.git /tmp/rlottie
   cmake -S /tmp/rlottie -B /tmp/rlottie/build -G Ninja \
     -DCMAKE_BUILD_TYPE=Release \
     -DCMAKE_CXX_FLAGS="-include cstdint" \
     -DBUILD_SHARED_LIBS=OFF \
     -DLOTTIE_MODULE=OFF \
     -DLOTTIE_THREAD=OFF
   cmake --build /tmp/rlottie/build

   g++ -O3 -std=c++17 tools/tgs2raw/main.cpp \
     -I/tmp/rlottie/inc \
     /tmp/rlottie/build/librlottie.a \
     -lz -lpthread \
     -o /usr/local/bin/tgs2raw
   strip /usr/local/bin/tgs2raw
   rm -rf /tmp/rlottie
   ```

3. **Build the Go bot binary:**
   ```bash
   CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /usr/local/bin/telestbot1 ./cmd/bot
   ```

4. **Create an unprivileged service user and configuration:**
   ```bash
   useradd -r -s /usr/sbin/nologin stickerbot
   install -d -m 750 -o root -g stickerbot /etc/telestbot1
   # Create a clean KEY=VALUE file without inline # comments:
   sed -E 's/[[:space:]]+#.*$//' .env.example | grep -E '^[A-Z0-9_]+=' > /etc/telestbot1/bot.env
   chown root:stickerbot /etc/telestbot1/bot.env
   chmod 640 /etc/telestbot1/bot.env
   # Edit /etc/telestbot1/bot.env and set BOT_TOKEN
   ```

5. **Install and start the systemd service:**
   ```bash
   cp deploy/telestbot1.service /etc/systemd/system/telestbot1.service
   systemctl daemon-reload
   systemctl enable --now telestbot1
   journalctl -u telestbot1 -f
   ```

---

## License

MIT
