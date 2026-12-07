# yt-dlp-web

A small web dashboard around [yt-dlp](https://github.com/yt-dlp/yt-dlp) for a handful of friends.
They paste a YouTube, TikTok or Instagram link and get the video, or just its sound.
It is a single Go binary with no third-party Go dependencies and the page embedded.
It runs on Linux, Windows and macOS.

Each friend gets a personal bookmark:

```
https://example.org:8800/<login>/<password>/yt-dlp
```

Every other URL answers **403 Forbidden**: `/`, `/favicon.ico`, a wrong password, a wrong last segment.

## What a friend can do

- Paste a link from YouTube, TikTok or Instagram. The page shows title, thumbnail and length,
  and estimates the file size where the site reports it.
- In an Instagram post with several videos (a carousel), pick the one to download.
  Photos in the post are listed but can't be downloaded.
- Pick **Video** (quality up to 4K/8K; MP4 "plays everywhere" or MKV "best quality") or **Audio only**
  (MP3, M4A, Opus, original, FLAC, WAV; bitrate for lossy formats).
- **Advanced settings**:
  - audio track / language (for videos with dubbed tracks)
  - subtitles embedded into the file (uploaded and auto-generated)
  - only part of the video (start/end time)
  - embed title/artist/chapters and the thumbnail as cover art
  - cut out sponsor segments with SponsorBlock (YouTube only)
  - exact video and audio streams for experts
- Watch progress, cancel, then **Save file**. Each friend sees only their own downloads.
  Files are deleted from the server after `file_retention` (default 24 h).

The last-used settings are remembered in the browser. The page works on phones and has a home-screen icon.

The page speaks **English and Russian**. It follows the browser's language, and the EN/RU switch
in the corner overrides that (the choice is kept in a cookie). Server messages are translated too.
The most common errors of yt-dlp and the sites are explained in plain words ("This video is private.",
"TikTok photo posts can't be downloaded."…); yt-dlp's own words stay in the download's **Details**.

## Security

- **Path = credentials.** The server checks `<login>/<password>` against the config.
  It compares fixed-size hashes in constant time, without stopping at the first mismatch.
- **Brute force:** 10 wrong logins from one IP within 15 minutes block that IP for 1 hour.
  For IPv6 the whole /64 is blocked. While blocked, the IP gets 403 even with the right password.
  Scanners probing random paths are not counted, so a friend's browser never locks itself out.
- **Nothing leaks the URL.** The server never logs request paths. Every response sends
  `Referrer-Policy: no-referrer`. The page loads no third-party scripts or styles
  (strict Content-Security-Policy). Thumbnails come straight from the sites, without a referrer.
- **Only YouTube, TikTok and Instagram by default** (`allowed_hosts`). Friends can't use the server
  to fetch arbitrary URLs, for example to reach your LAN.
- **No command injection.** yt-dlp is run without a shell. Every option comes from a fixed list
  or is validated against a strict pattern. The link always comes after `--`, and user config files
  are ignored (`--ignore-config`).
- **Cross-site requests** that could start downloads are refused: actions are POSTs that need a JSON
  body, and `Sec-Fetch-Site` is checked.
- HTTP hardening: header, read and idle timeouts, a body size limit, a cap on open connections,
  TLS 1.2+ when TLS is built in, and `X-Frame-Options`/`nosniff`/`noindex` headers.

Keep in mind:

- The password is part of the URL, so it is stored in the friend's bookmarks and browser history
  (and synced with their browser account). Anyone holding the link has access.
  Give every friend their own login so you can revoke one person by removing their entry and restarting.
- Generate passwords with `yt-dlp-web -genpass` (24 random characters).
  The server refuses passwords shorter than 12 characters.
- If a reverse proxy sits in front, turn off its access log or use a log format without the URI.

## Memory and disk protection (no OOM)

- yt-dlp and ffmpeg write files to disk, or to the RAM cache if you set one up (see below).
  The dashboard streams them to the browser in small chunks and never holds a whole file in its own memory.
  Range requests work, so interrupted downloads can resume.
- At most `max_concurrent_downloads` yt-dlp processes run (default 2); the rest wait in a queue.
  Link lookups are limited separately (`max_concurrent_probes`).
  Per-user and queue limits stop one person from filling the queue.
- Everything the server keeps is bounded: output lines, logs, lookup cache, job list, rate-limit table.
  The dashboard itself uses about 15 MB of RAM.
- On Linux, yt-dlp, ffmpeg and deno run with lower CPU priority and `oom_score_adj=1000`.
  If memory runs out, the kernel kills a download, not the dashboard or your other services.
  The systemd unit adds a hard memory cap (`MemoryMax`) for the whole service, plus `OOMPolicy=continue`.
- Canceling a download, or hitting `download_timeout`, kills the whole process tree
  (yt-dlp, ffmpeg, deno). Covered by tests on Linux and Windows.
- Disk limits: `max_file_size` per file, `max_storage` in total (oldest finished files are deleted first),
  and `min_free_space`, a floor that is also watched while a download is running.
  Live streams and videos longer than `max_duration` are refused.

## Sparing the SSD: temp folder and RAM cache

A download writes much more than the final file. yt-dlp saves video and audio separately, often in
many fragments. ffmpeg then merges them, converts audio and embeds subtitles or a cover, and each step
rewrites the file. Two settings move this work off the system disk.

**`temp_dir`**: all partial files and processing go there. Only the finished file is moved into
`download_dir`. Put it on another disk, for example an HDD: `"temp_dir": "/mnt/hdd/yt-dlp-web/temp"`.
The SSD then gets one write per download, the finished file. To keep downloads off the SSD entirely,
put `download_dir` on that disk too. `max_storage` and `min_free_space` cover both folders.
With the systemd unit, a folder on another disk needs a few extra lines, see the comments in
`deploy/yt-dlp-web.service`.

**RAM cache**: small downloads never touch a disk.

```json
"ram_dir": "/dev/shm/yt-dlp-web",
"ram_max": "1G",
"ram_max_file": "256M"
```

`/dev/shm` is a RAM file system (tmpfs) on every Linux system, and the systemd unit allows it as is.
Before downloading, the dashboard asks yt-dlp which streams it will fetch and how big they are.
The download then reuses that answer, so the site is asked only once.
Merging or converting needs about twice the final size, and that much is reserved in the cache:

| Final file | Where it is made |
|---|---|
| up to `ram_max_file`, and the cache has room | In RAM, and it stays there until it expires. Nothing is written to disk. |
| bigger, but twice its size fits the cache | In RAM, then saved to `download_dir` once. |
| too big, cache full, or size unknown in advance | On disk as before, in `temp_dir` if set. |

- `ram_max` is shared by all downloads, running and finished. When room is needed, cached files that
  their owner has already saved are dropped first, oldest first. A file nobody has fetched yet is
  never dropped early.
- YouTube's sizes are sometimes wrong. If a download outgrows its share and the cache has no room
  left, it starts over on disk. The same happens if the RAM file system itself fills up.
  The friend only notices that it takes longer.
- Instagram reports no sizes in advance, and neither does TikTok's sound for **Audio only**,
  so these downloads are made on disk. They are usually a few MB.
- The details log of each download says which way it went, for example "about 45 MB, working in RAM".
  The page footer shows how full the cache is.
- **Memory limit:** files in tmpfs count as the service's memory. Raise `MemoryHigh` and `MemoryMax`
  in the systemd unit by `ram_max`: for `"ram_max": "1G"`, use `MemoryHigh=1792M` and `MemoryMax=2G`.
  If the cache doesn't fit at least 512 MB below the limit, the dashboard lowers `ram_max` at startup
  and says so in the log.
- Choose `ram_max` so the machine keeps enough RAM for everything else.
  If the system swaps to the SSD, a crowded cache can still end up there.
- Restarting the service empties the cache, like the job list.
- Don't point `temp_dir` at a RAM folder. It has no size budget, so one long video could fill
  the memory. The dashboard warns about this at startup.
- On Windows or macOS, `ram_dir` must be a RAM disk, for example ImDisk on Windows.
  The dashboard can only check that a folder is really in RAM on Linux.

## Requirements on the server

- **yt-dlp**, kept up to date. The sites change often, and old versions break.
  The official release binary is easiest:
  `sudo curl -L https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp -o /usr/local/bin/yt-dlp && sudo chmod a+rx /usr/local/bin/yt-dlp`.
  Update it regularly, for example with a daily root cron job running `yt-dlp -U`.
- **ffmpeg**, for merging video+audio, converting audio, trimming and embedding: `sudo apt install ffmpeg`.
- **Deno**, the JavaScript runtime that current yt-dlp needs for YouTube.
  Put the binary on the service's `PATH`, for example `/usr/local/bin/deno`.
  See the [yt-dlp EJS wiki page](https://github.com/yt-dlp/yt-dlp/wiki/EJS).
  If deno lives elsewhere, add `"extra_args": ["--js-runtimes", "deno:/path/to/deno"]`.

## Build

Go 1.22 or newer. Cross-compiling needs nothing extra:

```sh
go build -o yt-dlp-web .                                # this machine
GOOS=linux GOARCH=amd64 go build -o yt-dlp-web .        # x86-64 Linux server
GOOS=linux GOARCH=arm64 go build -o yt-dlp-web .        # Raspberry Pi 3/4/5 with a 64-bit OS
GOOS=linux GOARCH=arm GOARM=7 go build -o yt-dlp-web .  # 32-bit Raspberry Pi OS
```

In PowerShell: `$env:GOOS='linux'; $env:GOARCH='amd64'; go build -o yt-dlp-web .`

Tests use a fake yt-dlp built into the test binary (no network): `go test ./...`

**Translations.** Texts are written in English in the code: `M("…")`/`N("…")` in Go, `t('…')` in
`web/app.js`, `{{.T "…"}}` in `web/index.html`. `web/lang/ru.json` maps each English text to Russian;
`{n|one|few|many}` picks plural forms. `go test` fails if a text has no translation or a translation
is no longer used. To add a language, add `web/lang/<code>.json` and an entry in `languages` in
`i18n.go`, plus its plural rule in `i18n.go` and `web/app.js` if it differs from English and Russian.

## Install on Linux (systemd)

```sh
sudo install -m 755 yt-dlp-web /usr/local/bin/
sudo mkdir -p /etc/yt-dlp-web
sudo install -m 600 config.example.json /etc/yt-dlp-web/config.json
yt-dlp-web -genpass                       # once per friend; paste into the config
sudo nano /etc/yt-dlp-web/config.json     # logins, passwords, HTTPS (see below)
sudo install -m 644 deploy/yt-dlp-web.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now yt-dlp-web
journalctl -u yt-dlp-web -f
```

The unit runs the service as a throwaway user (`DynamicUser`) with a read-only system.
Downloads and caches go to `/var/lib/yt-dlp-web`. The RAM cache in `/dev/shm` works as is.
For a folder on another disk, follow "Another disk" in the unit file.
Change the config, then run `sudo systemctl restart yt-dlp-web`.
Restarting clears the job list and its files.

### HTTPS: option A, built into yt-dlp-web

Set `"listen": ":8800"` and point `tls_cert`/`tls_key` at your certificate, for example Let's Encrypt.
The unit file contains commented `LoadCredential=` lines for certbot's files. With those, the private key
stays readable by root only. In that case use `"$CREDENTIALS_DIRECTORY/fullchain.pem"` and
`"$CREDENTIALS_DIRECTORY/privkey.pem"` in the config, and restart the service after renewals
(`certbot renew --deploy-hook "systemctl restart yt-dlp-web"`).
If the service reads the certificate files directly, renewed files are picked up within a minute without a restart.

No HSTS header is sent on purpose: HSTS applies to the whole host name,
and would affect other plain-HTTP services on the same domain.

### HTTPS: option B, behind a reverse proxy

Let the app listen locally, `"listen": "127.0.0.1:8801"` with `"trust_proxy_headers": true`,
so the brute-force limit sees real client IPs, and let the proxy serve `:8800`.

Caddy obtains the certificate itself (port 80 or 443 must be reachable for that) and does not log requests by default:

```
example.org:8800 {
	reverse_proxy 127.0.0.1:8801
}
```

nginx:

```nginx
server {
    listen 8800 ssl;
    server_name example.org;
    ssl_certificate     /etc/letsencrypt/live/example.org/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/example.org/privkey.pem;
    access_log off;                       # URLs contain passwords
    location / {
        proxy_pass http://127.0.0.1:8801;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;              # stream files instead of buffering them
        proxy_read_timeout 300s;          # looking up a link can take a while
    }
}
```

## Configuration

`config.json` (JSON; unknown keys are rejected so typos are caught). Sizes accept `500M`, `4G` etc.
Durations accept `90s`, `6h` or `2d`. `0` means no limit where that makes sense.

| Key | Default | Meaning |
|---|---|---|
| `listen` | `:8800` | Address to listen on. |
| `tls_cert`, `tls_key` | empty | PEM certificate and key for built-in HTTPS. Empty = plain HTTP (behind a proxy). `$VARS` are expanded. |
| `trust_proxy_headers` | `false` | Use `X-Forwarded-For` for client IPs. Only enable behind your own reverse proxy. |
| `users` | — | List of `{"login", "password"}`. Characters `A-Z a-z 0-9 . _ ~ -`; password 12-128 characters. |
| `download_dir` | `downloads` | Where job folders (`job-<id>`) are created. Only such folders are ever deleted. |
| `temp_dir` | empty | Folder for partial files and processing. Only finished files are moved to `download_dir`. Empty = inside `download_dir`. See [Sparing the SSD](#sparing-the-ssd-temp-folder-and-ram-cache). |
| `ram_dir` | empty | Folder in RAM (tmpfs), e.g. `/dev/shm/yt-dlp-web`, for downloads that fit `ram_max`. Empty = no RAM cache. |
| `ram_max` | `1G` | How much of `ram_dir` all downloads may use together, running and finished. At least `32M`. |
| `ram_max_file` | `ram_max`/4 | Largest finished file that stays in RAM. Bigger files that fit the cache while processing are made in RAM, then saved to `download_dir`. At most half of `ram_max`. |
| `yt_dlp_path` | `yt-dlp` | yt-dlp executable. |
| `ffmpeg_location` | empty | Passed as `--ffmpeg-location` if set. |
| `extra_args` | `[]` | Extra yt-dlp arguments from you (never from users), e.g. `["--cookies", "/var/lib/yt-dlp-web/cookies.txt"]`. |
| `allowed_hosts` | YouTube, TikTok and Instagram domains | Link hosts users may download from (subdomains included). `"*"` allows anything, including your LAN. The link box names the allowed sites. |
| `max_concurrent_downloads` | `2` | yt-dlp downloads running at once. |
| `max_concurrent_probes` | `2` | Link lookups (title/formats) running at once. |
| `max_queued_jobs` | `20` | Waiting downloads for all users together. |
| `max_active_jobs_per_user` | `5` | Queued + running downloads per user. |
| `max_connections` | `256` | Open connections. |
| `max_file_size` | `4G` | Largest stream yt-dlp will fetch (`--max-filesize`). A watchdog also stops jobs whose folder grows past 3× this. |
| `max_storage` | `20G` | Total size of `download_dir` and `temp_dir` (the RAM cache has its own limit). Before a new download starts, the oldest finished files are deleted to stay below it. |
| `min_free_space` | `2G` | Free disk space to keep on the disks of `download_dir` and `temp_dir` (checked on Linux and Windows). Before a download starts, the oldest finished files are deleted to get above it; if that is not enough, the download fails with a message. A running download is stopped if free space drops below it. |
| `max_duration` | `6h` | Longer videos are refused. |
| `file_retention` | `24h` | How long finished files stay downloadable. |
| `download_timeout` | `4h` | A download running longer is killed. |
| `probe_timeout` | `90s` | Time limit for looking up a link. |

## Troubleshooting

- **"Sign in to confirm you're not a bot"**: YouTube distrusts many server and VPS IP addresses.
  Export cookies from a browser session (a secondary account is wise), copy the file to
  `/var/lib/yt-dlp-web/cookies.txt`, and set `"extra_args": ["--cookies", "/var/lib/yt-dlp-web/cookies.txt"]`.
- **"n challenge solving failed" in the details log, missing qualities, or downloads stuck at "Downloading…"**:
  update yt-dlp (`yt-dlp -U`) and make sure Deno is installed and on the `PATH`.
- **"links from www.tiktok.com are not allowed on this server"** after an update: your `config.json`
  lists `allowed_hosts` itself. Add `"tiktok.com"` and `"instagram.com"` to the list.
- **Instagram: "The site wants a signed-in account for this"**: Instagram limits anonymous access,
  especially from server IP addresses, and some posts need an account anyway. Add cookies of an
  Instagram account (a secondary one is wise) as described for YouTube above. One `cookies.txt`
  can hold the cookies of several sites.
- **"The site blocks the server's IP address"** or **"not available in the server's country"**:
  let yt-dlp go through a proxy in another country, e.g. `"extra_args": ["--proxy", "socks5://127.0.0.1:1080"]`.
- **TikTok photo posts** (slideshows) can't be downloaded: yt-dlp doesn't support them.
- **TikTok's Audio only differs from the video**: it saves the post's sound, the track named under
  the video, as `yt-dlp -x` does. When the video has its own sound, that is the same sound, often in
  better quality than inside the video file. When a video uses a song from TikTok's library, you get
  that song, which may not match what the video plays, for example without a voice-over.
- **"Access denied"** on a friend's phone: they opened a truncated link, or their IP was blocked
  after wrong attempts (wait an hour or restart the service).
- **Details** under each download shows the last lines of yt-dlp's output (server paths removed).
