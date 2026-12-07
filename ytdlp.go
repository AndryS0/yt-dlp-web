package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Everything the browser sends is validated against these patterns before
// it gets anywhere near the yt-dlp command line. Each value becomes its own
// argv element (no shell is involved) and the URL always follows "--", so a
// value can never be interpreted as an extra option.
var (
	formatIDRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	langCodeRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,31}$`)
	errorPrefixRe = regexp.MustCompile(`^\[[^\]]{1,40}\] [^ :]{1,80}: `)
)

const (
	progressTemplate    = "download:@@P %(progress.status)s|%(progress.downloaded_bytes)s|%(progress.total_bytes)s|%(progress.total_bytes_estimate)s|%(progress.speed)s|%(progress.eta)s|%(progress.fragment_index)s|%(progress.fragment_count)s"
	postprocessTemplate = "postprocess:@@PP %(progress.status)s|%(progress.postprocessor)s"
	outputTemplate      = "%(title).150B.%(ext)s"
)

// normalizeURL checks a pasted link and returns it in canonical form.
func normalizeURL(raw string, cfg *Config) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", badRequest(M("paste a video link first"))
	}
	if len(s) > 2048 {
		return "", badRequest(M("that link is too long"))
	}
	notALink := badRequest(M("that doesn't look like a valid link"))
	if strings.ContainsAny(s, " \t\r\n\\") {
		return "", notALink
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", notALink
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if !cfg.hostAllowed(host) {
		return "", badRequest(M("links from {host} are not allowed on this server", "host", host))
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), nil
}

// JobRequest is the JSON body of POST /api/jobs.
type JobRequest struct {
	URL            string   `json:"url"`
	Title          string   `json:"title"`
	Mode           string   `json:"mode"`
	Quality        string   `json:"quality"`
	Container      string   `json:"container"`
	AudioFormat    string   `json:"audio_format"`
	AudioQuality   string   `json:"audio_quality"`
	AudioLang      string   `json:"audio_lang"`
	VideoFormatID  string   `json:"video_format_id"`
	AudioFormatID  string   `json:"audio_format_id"`
	Subtitles      []string `json:"subtitles"`
	AutoSubtitle   string   `json:"auto_subtitle"`
	TrimStart      string   `json:"trim_start"`
	TrimEnd        string   `json:"trim_end"`
	EmbedMetadata  bool     `json:"embed_metadata"`
	EmbedThumbnail bool     `json:"embed_thumbnail"`
	SponsorBlock   bool     `json:"sponsorblock"`
	Item           int      `json:"item"` // in a post with several videos; 0 = the first
}

// JobSpec is a validated JobRequest.
type JobSpec struct {
	URL            string
	Title          string
	Audio          bool
	Height         int    // 0 = best available
	Container      string // mp4 | mkv
	AudioFormat    string // best | mp3 | m4a | opus | flac | wav
	AudioQuality   string // "" | "0" | "320K" ...
	AudioLang      string
	VideoFormatID  string
	AudioFormatID  string // "" (automatic) | "none" | format id
	SubLangs       []string
	AutoSub        string
	TrimStart      float64 // -1 = from the beginning
	TrimEnd        float64 // -1 = to the end
	EmbedMetadata  bool
	EmbedThumbnail bool
	SponsorBlock   bool
	Item           int // position in a post (Instagram carousel); 0 = the first
}

// playlistItem is the --playlist-items value: the chosen item of a post. A
// plain video ignores it.
func (s *JobSpec) playlistItem() string { return strconv.Itoa(max(1, s.Item)) }

func (req *JobRequest) validate(cfg *Config) (*JobSpec, error) {
	u, err := normalizeURL(req.URL, cfg)
	if err != nil {
		return nil, err
	}
	s := &JobSpec{
		URL:            u,
		Title:          cleanTitle(req.Title),
		TrimStart:      -1,
		TrimEnd:        -1,
		EmbedMetadata:  req.EmbedMetadata,
		EmbedThumbnail: req.EmbedThumbnail,
		SponsorBlock:   req.SponsorBlock,
	}
	switch req.Mode {
	case "", "video":
	case "audio":
		s.Audio = true
	default:
		return nil, badRequest(M("unknown mode"))
	}

	if s.Audio {
		switch req.AudioFormat {
		case "", "mp3":
			s.AudioFormat = "mp3"
		case "m4a", "opus", "flac", "wav", "best":
			s.AudioFormat = req.AudioFormat
		default:
			return nil, badRequest(M("unknown audio format"))
		}
		switch req.AudioQuality {
		case "", "best":
			s.AudioQuality = "0"
		case "320", "256", "192", "160", "128", "96":
			s.AudioQuality = req.AudioQuality + "K"
		default:
			return nil, badRequest(M("unknown audio quality"))
		}
		if s.AudioFormat != "mp3" && s.AudioFormat != "m4a" && s.AudioFormat != "opus" {
			s.AudioQuality = "" // lossless or untouched: no bitrate to choose
		}
	} else {
		switch req.Quality {
		case "", "best":
		default:
			h, err := strconv.Atoi(req.Quality)
			if err != nil || h < 1 || h > 10000 {
				return nil, badRequest(M("unknown quality"))
			}
			s.Height = h
		}
		switch req.Container {
		case "", "mp4":
			s.Container = "mp4"
		case "mkv":
			s.Container = "mkv"
		default:
			return nil, badRequest(M("unknown file type"))
		}
		if req.VideoFormatID != "" {
			if !formatIDRe.MatchString(req.VideoFormatID) {
				return nil, badRequest(M("invalid video format id"))
			}
			s.VideoFormatID = req.VideoFormatID
		}
		seen := map[string]bool{}
		for _, l := range req.Subtitles {
			if !langCodeRe.MatchString(l) {
				return nil, badRequest(M("invalid subtitle language"))
			}
			if !seen[l] {
				seen[l] = true
				s.SubLangs = append(s.SubLangs, l)
			}
		}
		if len(s.SubLangs) > 20 {
			return nil, badRequest(M("too many subtitle languages"))
		}
		if req.AutoSubtitle != "" {
			if !langCodeRe.MatchString(req.AutoSubtitle) {
				return nil, badRequest(M("invalid subtitle language"))
			}
			s.AutoSub = req.AutoSubtitle
		}
	}

	switch {
	case req.AudioFormatID == "":
	case req.AudioFormatID == "none":
		if s.Audio {
			return nil, badRequest(M("audio-only downloads need an audio stream"))
		}
		s.AudioFormatID = "none"
	case formatIDRe.MatchString(req.AudioFormatID):
		s.AudioFormatID = req.AudioFormatID
	default:
		return nil, badRequest(M("invalid audio format id"))
	}
	if req.AudioLang != "" {
		if !langCodeRe.MatchString(req.AudioLang) {
			return nil, badRequest(M("invalid audio language"))
		}
		s.AudioLang = req.AudioLang
	}

	if s.TrimStart, err = parseTimestamp(req.TrimStart); err != nil {
		return nil, badRequest(M("start time: {problem}", "problem", msgOf(err)))
	}
	if s.TrimEnd, err = parseTimestamp(req.TrimEnd); err != nil {
		return nil, badRequest(M("end time: {problem}", "problem", msgOf(err)))
	}
	if s.TrimStart == 0 {
		s.TrimStart = -1 // "0:00" is the same as no start
	}
	if s.TrimStart >= 0 && s.TrimEnd >= 0 && s.TrimEnd <= s.TrimStart {
		return nil, badRequest(M("the end time must be after the start time"))
	}
	if s.TrimEnd == 0 {
		return nil, badRequest(M("the end time must be after 0:00"))
	}
	if req.Item < 0 || req.Item > maxPostItems {
		return nil, badRequest(M("invalid item number"))
	}
	s.Item = req.Item
	return s, nil
}

// parseTimestamp accepts SS, MM:SS or HH:MM:SS with an optional fraction.
// An empty string returns -1.
func parseTimestamp(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return -1, nil
	}
	bad := badRequest(M("use a time like 75, 1:15 or 1:02:03"))
	parts := strings.Split(s, ":")
	if len(parts) > 3 {
		return 0, bad
	}
	total := 0.0
	for i, p := range parts {
		last := i == len(parts)-1
		if p == "" || len(p) > 12 {
			return 0, bad
		}
		dot := false
		for j, c := range p {
			switch {
			case c >= '0' && c <= '9':
			case c == '.' && last && !dot && j > 0 && j < len(p)-1:
				dot = true
			default:
				return 0, bad
			}
		}
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0, bad
		}
		if i > 0 && v >= 60 {
			return 0, bad
		}
		total = total*60 + v
	}
	if total > 48*3600 {
		return 0, bad
	}
	return total, nil
}

func cleanTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return truncateRunes(strings.Join(strings.Fields(s), " "), 200)
}

// formatExpr is the -f selector for the "exact formats" (expert) choice.
func (s *JobSpec) formatExpr() string {
	langFilter := ""
	if s.AudioLang != "" {
		langFilter = "[language=" + s.AudioLang + "]"
	}
	v, a := s.VideoFormatID, s.AudioFormatID
	switch {
	case v != "" && a == "none":
		return v
	case v != "" && a == "":
		// If v already contains audio, yt-dlp drops the extra audio stream.
		return v + "+ba" + langFilter + "/" + v
	case v != "":
		return v + "+" + a
	case a == "none":
		return "bv/bv*"
	default:
		return "bv+" + a + "/bv*+" + a
	}
}

// formatDisplay names the exact streams chosen in expert mode.
func (s *JobSpec) formatDisplay(lang string) string {
	v, a := s.VideoFormatID, s.AudioFormatID
	if v == "" {
		v = M("auto").In(lang)
	}
	switch a {
	case "":
		return M("format {id} + auto audio", "id", v).In(lang)
	case "none":
		return M("format {id}, no audio", "id", v).In(lang)
	}
	return M("format {id}", "id", v+"+"+a).In(lang)
}

// summary describes the job in a few words, in lang.
func (s *JobSpec) summary(lang string) string {
	var parts []string
	if s.Audio {
		parts = append(parts, M("Audio").In(lang))
		switch {
		case s.AudioFormatID != "":
			parts = append(parts, M("format {id}", "id", s.AudioFormatID).In(lang))
		case s.AudioFormat == "best":
			parts = append(parts, M("original format").In(lang))
		}
		if s.AudioFormat != "best" {
			f := strings.ToUpper(s.AudioFormat)
			if s.AudioQuality != "" && s.AudioQuality != "0" {
				f += " " + strings.TrimSuffix(s.AudioQuality, "K") + "k"
			}
			parts = append(parts, f)
		}
	} else {
		parts = append(parts, M("Video").In(lang))
		switch {
		case s.VideoFormatID != "" || s.AudioFormatID != "":
			parts = append(parts, s.formatDisplay(lang))
		case s.Height > 0:
			parts = append(parts, strconv.Itoa(s.Height)+"p")
		default:
			parts = append(parts, M("best quality").In(lang))
		}
		parts = append(parts, strings.ToUpper(s.Container))
	}
	if s.Item > 0 {
		parts = append(parts, M("item {n}", "n", s.Item).In(lang))
	}
	if s.AudioLang != "" && s.AudioFormatID == "" {
		parts = append(parts, M("audio: {lang}", "lang", s.AudioLang).In(lang))
	}
	if len(s.SubLangs) > 0 || s.AutoSub != "" {
		parts = append(parts, M("subtitles").In(lang))
	}
	if s.TrimStart >= 0 || s.TrimEnd >= 0 {
		start, end := "0:00", M("end").In(lang)
		if s.TrimStart >= 0 {
			start = fmtClock(s.TrimStart)
		}
		if s.TrimEnd >= 0 {
			end = fmtClock(s.TrimEnd)
		}
		parts = append(parts, start+"–"+end)
	}
	if s.SponsorBlock {
		parts = append(parts, M("no sponsors").In(lang))
	}
	return strings.Join(parts, " · ")
}

// args builds the yt-dlp command line for a download. The finished file ends
// up in home; work (if set) is where yt-dlp keeps partial files and does all
// merging and converting. With infoFile set, yt-dlp downloads from an earlier
// "-J" result instead of extracting the video information again.
func (s *JobSpec) args(cfg *Config, home, work, infoFile string) []string {
	a := []string{
		"--ignore-config",
		"--no-playlist", "--playlist-items", s.playlistItem(),
		"--newline", "--progress",
		"--progress-template", progressTemplate,
		"--progress-template", postprocessTemplate,
		"--no-mtime", "--windows-filenames",
		"--paths", "home:" + home,
		"--output", outputTemplate,
		"--socket-timeout", "30",
		"--match-filters", matchFilter(cfg),
	}
	if work != "" && work != home {
		a = append(a, "--paths", "temp:"+work)
	}
	if cfg.maxFileSize > 0 {
		a = append(a, "--max-filesize", strconv.FormatInt(cfg.maxFileSize, 10))
	}
	if cfg.FFmpegLocation != "" {
		a = append(a, "--ffmpeg-location", cfg.FFmpegLocation)
	}
	a = append(a, cfg.ExtraArgs...)
	a = append(a, s.selectArgs()...)
	a = append(a, s.processArgs()...)
	if infoFile != "" {
		return append(a, "--load-info-json", infoFile)
	}
	return append(a, "--", s.URL)
}

// infoArgs asks yt-dlp which formats it would download and how big they
// are, without downloading anything ("-J" with the same format selection).
func (s *JobSpec) infoArgs(cfg *Config) []string {
	a := []string{"--ignore-config", "--no-playlist", "--playlist-items", s.playlistItem(),
		"--dump-single-json", "--socket-timeout", "30"}
	a = append(a, cfg.ExtraArgs...)
	a = append(a, s.selectArgs()...)
	return append(a, "--", s.URL)
}

// selectArgs are the format selection options (-f and -S).
func (s *JobSpec) selectArgs() []string {
	langFilter := ""
	if s.AudioLang != "" {
		langFilter = "[language=" + s.AudioLang + "]"
	}
	if s.Audio {
		f := "ba/b"
		switch {
		case s.AudioFormatID != "":
			f = s.AudioFormatID
		case langFilter != "":
			f = "ba" + langFilter + "/b" + langFilter
		}
		// Prefer a source that needs no re-encoding for the chosen format.
		switch s.AudioFormat {
		case "m4a":
			return []string{"-f", f, "-S", "lang,acodec:aac"}
		case "opus":
			return []string{"-f", f, "-S", "lang,acodec:opus"}
		}
		return []string{"-f", f}
	}
	var f string
	switch {
	case s.VideoFormatID != "" || s.AudioFormatID != "":
		f = s.formatExpr()
	case langFilter != "":
		f = "bv+ba" + langFilter + "/bv*+ba" + langFilter + "/b" + langFilter
	default:
		f = "bv*+ba/b"
	}
	sortSpec := "lang,res"
	if s.Height > 0 {
		sortSpec = "lang,res:" + strconv.Itoa(s.Height)
	}
	if s.Container == "mp4" {
		// Same idea as yt-dlp's "-t mp4" preset, but the chosen resolution
		// wins over the codec: H.264/AAC where it exists, VP9/AV1 only when
		// the resolution is not available in H.264.
		sortSpec += ",vcodec:h264,hdr:sdr,acodec:aac"
	}
	return []string{"-f", f, "-S", sortSpec}
}

// processArgs are the merging, converting and embedding options.
func (s *JobSpec) processArgs() []string {
	var a []string
	if s.Audio {
		a = append(a, "-x")
		if s.AudioFormat != "best" {
			a = append(a, "--audio-format", s.AudioFormat)
		}
		if s.AudioQuality != "" {
			a = append(a, "--audio-quality", s.AudioQuality)
		}
	} else {
		a = append(a, "--merge-output-format", s.Container, "--remux-video", s.Container)
		if len(s.SubLangs) > 0 || s.AutoSub != "" {
			langs := append([]string(nil), s.SubLangs...)
			if len(s.SubLangs) > 0 {
				a = append(a, "--write-subs")
			}
			if s.AutoSub != "" {
				a = append(a, "--write-auto-subs")
				dup := false
				for _, l := range langs {
					dup = dup || l == s.AutoSub
				}
				if !dup {
					langs = append(langs, s.AutoSub)
				}
			}
			a = append(a, "--sub-langs", strings.Join(langs, ","), "--embed-subs")
		}
	}

	if s.EmbedMetadata {
		a = append(a, "--embed-metadata")
	}
	if s.EmbedThumbnail && !(s.Audio && s.AudioFormat == "wav") {
		a = append(a, "--embed-thumbnail")
	}
	if s.SponsorBlock {
		cats := "sponsor,selfpromo,interaction"
		if s.Audio {
			cats += ",music_offtopic"
		}
		a = append(a, "--sponsorblock-remove", cats)
	}
	if s.TrimStart >= 0 || s.TrimEnd >= 0 {
		start, end := "0", "inf"
		if s.TrimStart >= 0 {
			start = strconv.FormatFloat(s.TrimStart, 'f', -1, 64)
		}
		if s.TrimEnd >= 0 {
			end = strconv.FormatFloat(s.TrimEnd, 'f', -1, 64)
		}
		a = append(a, "--download-sections", "*"+start+"-"+end)
	}
	return a
}

// selectionInfo is the part of yt-dlp's "-J" output needed to size a job.
type selectionInfo struct {
	Type             string       `json:"_type"`
	Title            string       `json:"title"`
	IsLive           bool         `json:"is_live"`
	LiveStatus       string       `json:"live_status"`
	Duration         float64      `json:"duration"`
	Filesize         float64      `json:"filesize"`
	FilesizeApprox   float64      `json:"filesize_approx"`
	TBR              float64      `json:"tbr"`
	RequestedFormats []formatSize `json:"requested_formats"`
}

type formatSize struct {
	Filesize       float64 `json:"filesize"`
	FilesizeApprox float64 `json:"filesize_approx"`
	TBR            float64 `json:"tbr"`
}

// onlyEntry unwraps the playlist yt-dlp prints for one item of a post
// (-J --playlist-items N). The download then loads the item as a plain video:
// yt-dlp cannot load such a playlist back and would fetch the page again.
func onlyEntry(data []byte) []byte {
	var p struct {
		Type    string            `json:"_type"`
		Entries []json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(data, &p) != nil || (p.Type != "playlist" && p.Type != "multi_video") ||
		len(p.Entries) != 1 || len(p.Entries[0]) == 0 || p.Entries[0][0] != '{' {
		return data
	}
	return p.Entries[0]
}

func parseSelection(data []byte) (*selectionInfo, error) {
	var si selectionInfo
	if err := json.Unmarshal(data, &si); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			return nil, failure(M("could not understand yt-dlp's output"))
		}
	}
	return &si, nil
}

// sizeEstimate predicts how much space a job needs.
type sizeEstimate struct {
	known bool
	final int64 // the finished file
	peak  int64 // the most that exists at once while downloading and processing
}

// estimate sizes the job from the formats yt-dlp selected. Merging and every
// embed step write a full copy next to the original, so the peak is about
// twice the result (more when audio is re-encoded).
func (s *JobSpec) estimate(si *selectionInfo) sizeEstimate {
	if si == nil || si.Type == "playlist" || si.Type == "multi_video" {
		return sizeEstimate{}
	}
	dur := si.Duration
	sizeOf := func(exact, approx, kbps float64) float64 {
		switch {
		case exact > 0:
			return exact
		case approx > 0:
			return approx
		case kbps > 0 && dur > 0:
			return kbps * 125 * dur
		}
		return 0
	}
	var src float64
	if len(si.RequestedFormats) > 0 {
		for _, f := range si.RequestedFormats {
			v := sizeOf(f.Filesize, f.FilesizeApprox, f.TBR)
			if v <= 0 {
				return sizeEstimate{}
			}
			src += v
		}
	} else if src = sizeOf(si.Filesize, si.FilesizeApprox, si.TBR); src <= 0 {
		return sizeEstimate{}
	}

	length := dur
	if (s.TrimStart >= 0 || s.TrimEnd >= 0) && dur > 0 {
		start, end := max(s.TrimStart, 0), dur
		if s.TrimEnd >= 0 {
			end = min(s.TrimEnd, dur)
		}
		length = max(end-start, 0)
		src *= length / dur
	}

	out, transcoded := src, false
	if s.Audio && length > 0 {
		kbps := 0.0
		switch s.AudioFormat {
		case "mp3":
			kbps = 320 // also the upper bound of "best" (VBR)
			if q, err := strconv.ParseFloat(strings.TrimSuffix(s.AudioQuality, "K"), 64); err == nil && q > 10 {
				kbps = q
			}
		case "flac":
			kbps = 1100
		case "wav":
			kbps = 1536
		}
		if kbps > 0 {
			out, transcoded = length*kbps*125, true
		}
	}
	final := max(src, out)
	peak := 2 * final
	if transcoded {
		peak = 2 * (src + out)
	}
	return sizeEstimate{known: true, final: int64(final), peak: int64(peak)}
}

func matchFilter(cfg *Config) string {
	f := "!is_live"
	if cfg.maxDuration > 0 {
		f += " & duration<=?" + strconv.Itoa(int(cfg.maxDuration.Seconds()))
	}
	return f
}

// cleanErrorMessage turns "ERROR: [youtube] abc: Video unavailable" into
// "Video unavailable".
func cleanErrorMessage(line string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(stripANSI(line)), "ERROR:"))
	s = errorPrefixRe.ReplaceAllString(s, "")
	return truncateRunes(s, 500)
}

// lastErrorMsg is yt-dlp's last ERROR line in text, or fallback.
func lastErrorMsg(text string, fallback Msg) Msg {
	msg := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(stripANSI(line))
		if strings.HasPrefix(line, "ERROR:") {
			msg = line
		}
	}
	if msg == "" {
		return fallback
	}
	return rawMsg(cleanErrorMessage(msg))
}

// ---- Probing: "yt-dlp -J" summarized for the dashboard ----

type FormatInfo struct {
	ID         string  `json:"id"`
	Ext        string  `json:"ext"`
	Res        int     `json:"res,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	FPS        float64 `json:"fps,omitempty"`
	VCodec     string  `json:"vcodec,omitempty"`
	ACodec     string  `json:"acodec,omitempty"`
	TBR        float64 `json:"tbr,omitempty"`
	ABR        float64 `json:"abr,omitempty"`
	Size       int64   `json:"size,omitempty"`
	SizeApprox bool    `json:"size_approx,omitempty"`
	Note       string  `json:"note,omitempty"`
	Language   string  `json:"language,omitempty"`
	HDR        string  `json:"hdr,omitempty"`
	Protocol   string  `json:"protocol,omitempty"`
	HasAudio   bool    `json:"has_audio,omitempty"`
	Channels   int     `json:"channels,omitempty"`
}

type AudioTrack struct {
	Lang     string `json:"lang"`
	Label    string `json:"label"`
	Original bool   `json:"original,omitempty"`
}

type SubInfo struct {
	Code string `json:"code"`
	Name string `json:"name,omitempty"`
}

type ProbeResult struct {
	ID            string       `json:"id"`
	Title         string       `json:"title"`
	Uploader      string       `json:"uploader,omitempty"`
	Site          string       `json:"site,omitempty"` // yt-dlp's extractor: youtube, tiktok, instagram…
	Duration      float64      `json:"duration,omitempty"`
	Thumbnail     string       `json:"thumbnail,omitempty"`
	IsLive        bool         `json:"is_live,omitempty"`
	IsUpcoming    bool         `json:"is_upcoming,omitempty"`
	IsPlaylist    bool         `json:"is_playlist,omitempty"` // a playlist or channel: not downloadable here
	PlaylistCount int          `json:"playlist_count,omitempty"`
	Heights       []int        `json:"heights"`
	AudioTracks   []AudioTrack `json:"audio_tracks"`
	VideoFormats  []FormatInfo `json:"video_formats"`
	AudioFormats  []FormatInfo `json:"audio_formats"`
	Subtitles     []SubInfo    `json:"subtitles"`
	AutoCaptions  []SubInfo    `json:"auto_captions"`

	// A post with several videos or photos (an Instagram carousel): the user
	// picks one item, which yt-dlp gets as --playlist-items <index>.
	Items []*ProbeResult `json:"items,omitempty"`
	Index int            `json:"index,omitempty"` // an item's position in its post
}

// maxPostItems is how many entries the link lookup asks yt-dlp for. Posts
// have at most 20 items; for playlists only the first few matter.
const maxPostItems = 20

var errPostWithoutVideo = &userError{http.StatusUnprocessableEntity, M("This post has no video.")}

type rawSub struct {
	Name string `json:"name"`
}

type rawFormat struct {
	FormatID           string  `json:"format_id"`
	Ext                string  `json:"ext"`
	VCodec             *string `json:"vcodec"`
	ACodec             *string `json:"acodec"`
	Width              float64 `json:"width"`
	Height             float64 `json:"height"`
	FPS                float64 `json:"fps"`
	TBR                float64 `json:"tbr"`
	ABR                float64 `json:"abr"`
	Filesize           float64 `json:"filesize"`
	FilesizeApprox     float64 `json:"filesize_approx"`
	FormatNote         string  `json:"format_note"`
	Language           string  `json:"language"`
	LanguagePreference float64 `json:"language_preference"`
	AudioChannels      float64 `json:"audio_channels"`
	DynamicRange       string  `json:"dynamic_range"`
	Protocol           string  `json:"protocol"`
	HasDRM             any     `json:"has_drm"`
}

type rawInfo struct {
	Type             string              `json:"_type"`
	ID               string              `json:"id"`
	Title            string              `json:"title"`
	Uploader         string              `json:"uploader"`
	Channel          string              `json:"channel"`
	ExtractorKey     string              `json:"extractor_key"`
	Duration         float64             `json:"duration"`
	Thumbnail        string              `json:"thumbnail"`
	IsLive           bool                `json:"is_live"`
	LiveStatus       string              `json:"live_status"`
	PlaylistCount    float64             `json:"playlist_count"`
	PlaylistIndex    float64             `json:"playlist_index"`
	RequestedEntries []float64           `json:"requested_entries"`
	Entries          []*rawInfo          `json:"entries"` // null for an item yt-dlp could not read
	Formats          []rawFormat         `json:"formats"`
	Subtitles        map[string][]rawSub `json:"subtitles"`
	AutoCaptions     map[string][]rawSub `json:"automatic_captions"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func resolutionOf(w, h float64) int {
	switch {
	case w > 0 && h > 0:
		return int(min(w, h)) // yt-dlp's "res": the smaller side, so vertical videos work too
	case h > 0:
		return int(h)
	}
	return 0
}

// trackLabel turns "English original (default), medium" into "English original".
func trackLabel(note string) string {
	var keep []string
	for _, part := range strings.Split(note, ",") {
		p := strings.TrimSpace(strings.ReplaceAll(part, "(default)", ""))
		switch strings.ToLower(p) {
		case "", "ultralow", "low", "medium", "high", "drc", "default":
			continue
		}
		keep = append(keep, p)
	}
	return strings.Join(keep, ", ")
}

func parseProbe(data []byte) (*ProbeResult, error) {
	var info rawInfo
	if err := json.Unmarshal(data, &info); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) { // odd field types are skipped, anything else is fatal
			return nil, failure(M("could not understand yt-dlp's output"))
		}
	}
	if info.Type != "playlist" && info.Type != "multi_video" {
		return mediaResult(&info), nil
	}
	res := baseResult(&info)
	items := postItems(&info)
	if items == nil {
		res.IsPlaylist = true
		res.PlaylistCount = int(info.PlaylistCount)
		return res, nil
	}
	if !slices.ContainsFunc(items, hasMedia) {
		return nil, errPostWithoutVideo
	}
	for _, it := range items {
		if res.Thumbnail == "" && hasMedia(it) {
			res.Thumbnail = it.Thumbnail
		}
	}
	res.Items = items
	return res, nil
}

func hasMedia(r *ProbeResult) bool { return len(r.VideoFormats)+len(r.AudioFormats) > 0 }

// baseResult has what every link has: title, uploader, thumbnail…
func baseResult(info *rawInfo) *ProbeResult {
	res := &ProbeResult{
		ID:           info.ID,
		Title:        truncateRunes(info.Title, 300),
		Uploader:     truncateRunes(info.Uploader, 120),
		Site:         strings.ToLower(info.ExtractorKey),
		Duration:     info.Duration,
		IsLive:       info.IsLive || info.LiveStatus == "is_live",
		IsUpcoming:   info.LiveStatus == "is_upcoming",
		Heights:      []int{},
		AudioTracks:  []AudioTrack{},
		VideoFormats: []FormatInfo{},
		AudioFormats: []FormatInfo{},
		Subtitles:    []SubInfo{},
		AutoCaptions: []SubInfo{},
	}
	if res.Uploader == "" {
		res.Uploader = truncateRunes(info.Channel, 120)
	}
	if strings.HasPrefix(info.Thumbnail, "https://") && len(info.Thumbnail) < 2048 {
		res.Thumbnail = info.Thumbnail
	}
	return res
}

// postItems lists the items of a post with several videos or photos. Their
// entries are complete, while the entries of a playlist or a channel are only
// links (--flat-playlist), so nil means "not a post".
func postItems(info *rawInfo) []*ProbeResult {
	if len(info.Entries) == 0 {
		return nil
	}
	items := make([]*ProbeResult, 0, len(info.Entries))
	for i, e := range info.Entries {
		index := i + 1
		if i < len(info.RequestedEntries) && info.RequestedEntries[i] >= 1 {
			index = int(info.RequestedEntries[i])
		}
		var item *ProbeResult
		switch {
		case e == nil: // yt-dlp could not read it; usually a photo
			item = baseResult(&rawInfo{})
		case e.Type != "" && e.Type != "video":
			return nil
		default:
			if e.PlaylistIndex >= 1 {
				index = int(e.PlaylistIndex)
			}
			item = mediaResult(e)
		}
		item.Index = index
		items = append(items, item)
	}
	return items
}

// mediaResult summarizes one video: its formats, audio tracks and subtitles.
func mediaResult(info *rawInfo) *ProbeResult {
	res := baseResult(info)

	type track struct {
		label    string
		abr      float64
		original bool
	}
	tracks := map[string]*track{}
	heights := map[int]bool{}
	for _, f := range info.Formats {
		if f.Ext == "mhtml" || f.Protocol == "mhtml" || f.HasDRM == true {
			continue // storyboards and DRM-protected formats are useless here
		}
		vc, ac := deref(f.VCodec), deref(f.ACodec)
		if vc == "none" && ac == "none" {
			continue
		}
		fi := FormatInfo{
			ID: f.FormatID, Ext: f.Ext, Width: int(f.Width), Height: int(f.Height), FPS: f.FPS,
			VCodec: vc, ACodec: ac, TBR: f.TBR, ABR: f.ABR, Note: truncateRunes(f.FormatNote, 80),
			Language: f.Language, HDR: f.DynamicRange, Protocol: f.Protocol, Channels: int(f.AudioChannels),
			Size: int64(f.Filesize),
		}
		if fi.Size <= 0 {
			fi.Size = int64(f.FilesizeApprox)
			fi.SizeApprox = fi.Size > 0
		}
		validID := formatIDRe.MatchString(f.FormatID)
		if vc == "none" { // audio only
			if f.Language != "" && langCodeRe.MatchString(f.Language) {
				t := tracks[f.Language]
				if t == nil {
					t = &track{abr: -1}
					tracks[f.Language] = t
				}
				if f.LanguagePreference > 0 || strings.Contains(strings.ToLower(f.FormatNote), "original") {
					t.original = true
				}
				if f.ABR > t.abr {
					t.abr = f.ABR
					t.label = trackLabel(f.FormatNote)
				}
			} else {
				fi.Language = ""
			}
			if validID {
				res.AudioFormats = append(res.AudioFormats, fi)
			}
			continue
		}
		fi.Res = resolutionOf(f.Width, f.Height)
		fi.HasAudio = ac != "none"
		if fi.Res > 0 {
			heights[fi.Res] = true
		}
		if validID {
			res.VideoFormats = append(res.VideoFormats, fi)
		}
	}

	for h := range heights {
		res.Heights = append(res.Heights, h)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(res.Heights)))

	if len(tracks) > 1 {
		for lang, t := range tracks {
			label := t.label
			if label == "" {
				label = lang
			}
			res.AudioTracks = append(res.AudioTracks, AudioTrack{Lang: lang, Label: label, Original: t.original})
		}
		sort.Slice(res.AudioTracks, func(i, j int) bool {
			a, b := res.AudioTracks[i], res.AudioTracks[j]
			if a.Original != b.Original {
				return a.Original
			}
			return strings.ToLower(a.Label) < strings.ToLower(b.Label)
		})
	}

	sort.SliceStable(res.VideoFormats, func(i, j int) bool {
		a, b := res.VideoFormats[i], res.VideoFormats[j]
		if a.Res != b.Res {
			return a.Res > b.Res
		}
		if a.FPS != b.FPS {
			return a.FPS > b.FPS
		}
		if a.HasAudio != b.HasAudio {
			return !a.HasAudio
		}
		return a.TBR > b.TBR
	})
	isOriginal := func(lang string) bool { t := tracks[lang]; return t != nil && t.original }
	sort.SliceStable(res.AudioFormats, func(i, j int) bool {
		a, b := res.AudioFormats[i], res.AudioFormats[j]
		if oa, ob := isOriginal(a.Language), isOriginal(b.Language); oa != ob {
			return oa
		}
		if a.Language != b.Language {
			return a.Language < b.Language
		}
		return a.ABR > b.ABR
	})
	if len(res.VideoFormats) > 400 {
		res.VideoFormats = res.VideoFormats[:400]
	}
	if len(res.AudioFormats) > 400 {
		res.AudioFormats = res.AudioFormats[:400]
	}
	res.Subtitles = subtitleList(info.Subtitles)
	res.AutoCaptions = subtitleList(info.AutoCaptions)
	return res
}

func subtitleList(m map[string][]rawSub) []SubInfo {
	out := []SubInfo{}
	for code, entries := range m {
		if code == "live_chat" || !langCodeRe.MatchString(code) {
			continue
		}
		name := ""
		for _, e := range entries {
			if e.Name != "" {
				name = truncateRunes(e.Name, 80)
				break
			}
		}
		out = append(out, SubInfo{Code: code, Name: name})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Name, out[j].Name
		if a == "" {
			a = out[i].Code
		}
		if b == "" {
			b = out[j].Code
		}
		if strings.EqualFold(a, b) {
			return out[i].Code < out[j].Code
		}
		return strings.ToLower(a) < strings.ToLower(b)
	})
	if len(out) > 300 {
		out = out[:300]
	}
	return out
}

// Prober runs "yt-dlp -J" with a concurrency limit and a small cache, so
// pasting the same link twice (or into two browsers) costs one run.
type Prober struct {
	cfg   *Config
	slots chan struct{}
	mu    sync.Mutex
	cache map[string]probeEntry
}

type probeEntry struct {
	res *ProbeResult
	at  time.Time
}

const (
	probeCacheTTL  = 10 * time.Minute
	probeCacheMax  = 64
	maxProbeOutput = 32 << 20 // yt-dlp -J for one video is usually 0.1-2 MB
)

func newProber(cfg *Config) *Prober {
	return &Prober{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrentProbes), cache: map[string]probeEntry{}}
}

func (p *Prober) cached(u string) *ProbeResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.cache[u]; ok && time.Since(e.at) < probeCacheTTL {
		return e.res
	}
	return nil
}

func (p *Prober) store(u string, res *ProbeResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cache) >= probeCacheMax {
		oldest := ""
		var at time.Time
		for k, e := range p.cache {
			if oldest == "" || e.at.Before(at) {
				oldest, at = k, e.at
			}
		}
		delete(p.cache, oldest)
	}
	p.cache[u] = probeEntry{res: res, at: time.Now()}
}

func (p *Prober) cleanup() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.cache {
		if time.Since(e.at) >= probeCacheTTL {
			delete(p.cache, k)
		}
	}
}

func (p *Prober) probe(ctx context.Context, u string) (*ProbeResult, error) {
	if res := p.cached(u); res != nil {
		return res, nil
	}
	wait := time.NewTimer(p.cfg.probeTimeout)
	defer wait.Stop()
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-wait.C:
		return nil, &userError{503, M("the server is busy right now, try again in a minute")}
	}
	defer func() { <-p.slots }()
	if res := p.cached(u); res != nil {
		return res, nil
	}

	runCtx, cancel := context.WithTimeout(ctx, p.cfg.probeTimeout)
	defer cancel()
	// Photos in a post make yt-dlp report errors for those items; with
	// --ignore-errors the post's videos still come back.
	args := []string{"--ignore-config", "--no-playlist", "--flat-playlist", "--ignore-errors",
		"--playlist-items", "1:" + strconv.Itoa(maxPostItems), "--dump-single-json", "--socket-timeout", "20"}
	args = append(args, p.cfg.ExtraArgs...)
	args = append(args, "--", u)
	cmd := exec.CommandContext(runCtx, p.cfg.YtDlpPath, args...)
	stdout := &cappedBuffer{limit: maxProbeOutput, onOverflow: cancel}
	stderr := &tailBuffer{limit: 16 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = childEnv()
	prepareCmd(cmd)
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		log.Printf("probe: starting yt-dlp: %v", err)
		return nil, &userError{500, M("the server could not start yt-dlp")}
	}
	afterStart(cmd.Process.Pid)
	waitErr := cmd.Wait()
	switch {
	case stdout.overflow:
		return nil, &userError{502, M("the video information is too large to process")}
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return nil, &userError{504, M("timed out while reading the link, try again")}
	}
	res, err := parseProbe(stdout.buf.Bytes())
	switch {
	case errors.Is(err, errPostWithoutVideo):
		return nil, err
	case waitErr != nil && (err != nil || len(res.Items) == 0):
		// Only a post survives failed items; otherwise yt-dlp printed "null".
		msg := lastErrorMsg(stderr.String(), M("yt-dlp could not read this link"))
		if msg.final() {
			// The page then doesn't suggest trying the download anyway.
			return nil, &userError{http.StatusUnprocessableEntity, msg}
		}
		return nil, &userError{502, msg}
	case err != nil:
		return nil, &userError{502, msgOf(err)}
	}
	p.store(u, res)
	return res, nil
}

func ytDlpVersion(cfg *Config) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cfg.YtDlpPath, "--version").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func checkFFmpeg(cfg *Config) error {
	bin := "ffmpeg"
	if cfg.FFmpegLocation != "" {
		bin = cfg.FFmpegLocation
	}
	if _, err := exec.LookPath(bin); err == nil {
		return nil
	}
	// ffmpeg_location may also be a directory that contains ffmpeg.
	for _, name := range []string{"ffmpeg", "ffmpeg.exe"} {
		if _, err := exec.LookPath(strings.TrimRight(bin, `/\`) + "/" + name); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%s not found", bin)
}
