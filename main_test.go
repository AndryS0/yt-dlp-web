package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake yt-dlp: with YTDLP_WEB_FAKE=1 it prints
// what the real one prints, so the whole job pipeline runs without network.
func TestMain(m *testing.M) {
	if os.Getenv("YTDLP_WEB_FAKE_CHILD") == "1" { // stands in for ffmpeg/deno
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	if os.Getenv("YTDLP_WEB_FAKE") == "1" {
		fakeYtDlp()
		return
	}
	os.Exit(m.Run())
}

const fakeProbeJSON = `{"_type":"video","id":"abc123","title":"Fake vidéo","duration":61,"uploader":"Someone",
"thumbnail":"https://i.ytimg.com/vi/abc123/hq.jpg","is_live":false,
"formats":[
 {"format_id":"sb0","ext":"mhtml","vcodec":"none","acodec":"none","protocol":"mhtml"},
 {"format_id":"140-0","ext":"m4a","vcodec":"none","acodec":"mp4a.40.2","abr":129.5,"filesize":1000,"language":"en","language_preference":10,"format_note":"English original (default), medium"},
 {"format_id":"251-0","ext":"webm","vcodec":"none","acodec":"opus","abr":130.1,"filesize":1100,"language":"en","language_preference":10,"format_note":"English original (default), medium"},
 {"format_id":"140-1","ext":"m4a","vcodec":"none","acodec":"mp4a.40.2","abr":129.5,"filesize":1000,"language":"de","language_preference":-1,"format_note":"German, medium"},
 {"format_id":"233-1","ext":"mp4","vcodec":"none","acodec":null,"language":"de","format_note":"Deutsch - dubbed","protocol":"m3u8_native"},
 {"format_id":"137","ext":"mp4","vcodec":"avc1.640028","acodec":"none","width":1920,"height":1080,"fps":30,"filesize":50000},
 {"format_id":"248","ext":"webm","vcodec":"vp9","acodec":"none","width":1920,"height":1080,"fps":"30","filesize_approx":40000},
 {"format_id":"18","ext":"mp4","vcodec":"avc1.42001E","acodec":"mp4a.40.2","width":640,"height":360,"fps":30},
 {"format_id":"999","ext":"mp4","vcodec":"avc1","acodec":"none","width":1080,"height":1920,"has_drm":true},
 {"format_id":"bad id;x","ext":"mp4","vcodec":"avc1","acodec":"none","width":426,"height":240}
],
"subtitles":{"en":[{"ext":"vtt","name":"English"}],"live_chat":[{"ext":"json"}]},
"automatic_captions":{"de":[{"ext":"vtt"},{"ext":"srt","name":"German"}]}}`

// Link keywords steer the fake: fail, nofile, slow, spawn, and the sizes
// "mid" (600 KB), "big" (claims 2 GB) and "liar" (claims 4 KB, writes 8 MB).
func fakeYtDlp() {
	args := os.Args[1:]
	var home, temp, link, infoFile string
	dump, selecting := false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--version":
			fmt.Println("2099.01.01-fake")
			os.Exit(0)
		case "--paths":
			if i+1 < len(args) {
				v := args[i+1]
				i++
				switch {
				case strings.HasPrefix(v, "home:"):
					home = strings.TrimPrefix(v, "home:")
				case strings.HasPrefix(v, "temp:"):
					temp = strings.TrimPrefix(v, "temp:")
				default:
					home = v
				}
			}
		case "--load-info-json":
			if i+1 < len(args) {
				infoFile = args[i+1]
				i++
			}
		case "--dump-single-json":
			dump = true
		case "-f":
			selecting = true
		case "--":
			if i+1 < len(args) {
				link = args[i+1]
			}
			i = len(args)
		}
	}
	if infoFile != "" { // downloading from an earlier -J result
		var info struct {
			WebpageURL string `json:"webpage_url"`
		}
		data, err := os.ReadFile(infoFile)
		if err != nil || json.Unmarshal(data, &info) != nil {
			fmt.Fprintln(os.Stderr, "ERROR: could not read the info file")
			os.Exit(1)
		}
		link = info.WebpageURL
	}
	if strings.Contains(link, "flaky") {
		fmt.Fprintln(os.Stderr, "ERROR: [youtube] abc123: Unable to download webpage: <urlopen error [Errno 110] Connection timed out>")
		os.Exit(1)
	}
	if strings.Contains(link, "fail") {
		fmt.Fprintln(os.Stderr, "WARNING: [youtube] something odd")
		fmt.Fprintln(os.Stderr, "\x1b[0;31mERROR:\x1b[0m [youtube] abc123: Video unavailable. This video is private")
		os.Exit(1)
	}
	reported, written := int64(4000), int64(4000)
	switch {
	case strings.Contains(link, "mid"):
		reported, written = 600_000, 600_000
	case strings.Contains(link, "big"):
		reported = 2 << 30
	case strings.Contains(link, "liar"):
		written = 8 << 20
	}
	if dump {
		if !selecting { // the dashboard's link lookup
			switch {
			case strings.Contains(link, "photos"): // a post of photos: each item fails
				fmt.Println(`{"_type":"playlist","id":"P0","title":"Post by someone","extractor_key":"Instagram","entries":[null,null],"requested_entries":[1,2]}`)
				fmt.Fprintln(os.Stderr, "ERROR: [Instagram] P0: No video formats found!")
				os.Exit(1)
			case strings.Contains(link, "post"): // a carousel: video, photo, video
				fmt.Println(fakePostJSON)
				fmt.Fprintln(os.Stderr, "ERROR: [Instagram] P2: No video formats found!")
				os.Exit(1)
			}
			fmt.Println(fakeProbeJSON)
			os.Exit(0)
		}
		fmt.Printf(`{"_type":"video","id":"abc123","title":"Fake vidéo","duration":61,"webpage_url":%q,`+
			`"requested_formats":[{"format_id":"137","filesize":%d},{"format_id":"140","filesize_approx":1000}]}`+"\n",
			link, reported-1000)
		os.Exit(0)
	}
	work := home
	if temp != "" {
		work = temp
	}
	fmt.Println("[youtube] Extracting URL: " + link)
	fmt.Println("[info] abc123: Downloading 1 format(s): 137+140")
	fmt.Println("[download] Destination: " + filepath.Join(work, "Fake vidéo.en.vtt"))
	fmt.Println("[download] Destination: " + filepath.Join(work, "Fake vidéo.f137.mp4"))
	if strings.Contains(link, "nofile") {
		fmt.Println("[download] Fake vidéo does not pass filter (!is_live), skipping ..")
		os.Exit(0)
	}
	if strings.Contains(link, "spawn") {
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "YTDLP_WEB_FAKE_CHILD=1")
		if err := child.Start(); err == nil {
			_ = os.WriteFile(os.Getenv("YTDLP_WEB_PIDFILE"), []byte(strconv.Itoa(child.Process.Pid)), 0o644)
		}
	}
	steps := 4
	if strings.Contains(link, "slow") {
		steps = 600 // ~30 s, long enough to be canceled
	}
	for i := 1; i <= steps; i++ {
		fmt.Printf("@@P downloading|%d|4000|NA|2048.5|%d|NA|NA\n", i*1000%4000, steps-i)
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Println("@@P finished|4000|4000|NA|NA|NA|NA|NA")
	fmt.Println("@@PP started|Merger")
	final := filepath.Join(work, "Fake vidéo.mp4")
	f, err := os.Create(final)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
	chunks := int64(1)
	if strings.Contains(link, "liar") && !strings.Contains(link, "quick") {
		chunks = 40 // ~2 s, so the RAM watchdog sees it grow
	}
	chunk := bytes.Repeat([]byte("x"), int(written/chunks))
	for c := int64(0); c < chunks; c++ {
		_, _ = f.Write(chunk)
		if chunks > 1 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	f.Close()
	_ = os.WriteFile(filepath.Join(work, "Fake vidéo.en.vtt"), []byte("WEBVTT"), 0o644)
	fmt.Println("@@PP finished|Merger")
	if work != home { // what yt-dlp's MoveFiles step does
		dst := filepath.Join(home, "Fake vidéo.mp4")
		fmt.Printf("[MoveFiles] Moving file %q to %q\n", final, dst)
		// shutil.move: rename, or copy and delete across file systems and mounts
		if err := os.Rename(final, dst); err != nil {
			if err := copyFile(final, dst); err != nil {
				fmt.Fprintln(os.Stderr, "ERROR:", err)
				os.Exit(1)
			}
			os.Remove(final)
		}
	}
	os.Exit(0)
}

const (
	alicePass = "correct-horse-battery"
	bobPass   = "another-long-secret"
	aliceBase = "/alice/" + alicePass + "/yt-dlp"
	bobBase   = "/bob/" + bobPass + "/yt-dlp"
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.Users = []userConfig{{Login: "alice", Password: alicePass}, {Login: "bob", Password: bobPass}}
	cfg.DownloadDir = t.TempDir()
	cfg.YtDlpPath = os.Args[0]
	cfg.MinFreeSpace = "0"
	if err := cfg.finish(); err != nil {
		t.Fatal(err)
	}
	return &cfg
}

func request(app http.Handler, method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "203.0.113.7:5555"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

func TestConfigValidation(t *testing.T) {
	bad := []userConfig{
		{Login: "alice", Password: "short"},
		{Login: "alice", Password: "<run: yt-dlp-web -genpass>"},
		{Login: "..", Password: "long-enough-password"},
		{Login: "a/b", Password: "long-enough-password"},
		{Login: "", Password: "long-enough-password"},
	}
	for _, u := range bad {
		cfg := defaultConfig()
		cfg.Users = []userConfig{u}
		if err := cfg.finish(); err == nil {
			t.Errorf("accepted bad user %q", u.Login)
		} else if strings.Contains(err.Error(), u.Password) {
			t.Errorf("error message leaks the password: %v", err)
		}
	}
	cfg := defaultConfig()
	cfg.Users = []userConfig{{Login: "a", Password: "aaaaaaaaaaaa"}, {Login: "a", Password: "bbbbbbbbbbbb"}}
	if cfg.finish() == nil {
		t.Error("accepted duplicate logins")
	}
	for in, want := range map[string]int64{"0": 0, "": 0, "4G": 4 << 30, "500M": 500 << 20, "1.5GiB": 3 << 29, "10KB": 10 << 10, "123": 123} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"-1G", "lots", "1Q"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) accepted", in)
		}
	}
	if d, err := parseDuration("2d"); err != nil || d != 48*time.Hour {
		t.Errorf("parseDuration(2d) = %v, %v", d, err)
	}

	for _, c := range []struct {
		name string
		mod  func(*Config)
	}{
		{"ram_dir equal to download_dir", func(c *Config) { c.RAMDir = c.DownloadDir }},
		{"ram_max below 32M", func(c *Config) { c.RAMDir = "ram"; c.RAMMax = "1M" }},
		{"ram_max_file above half of ram_max", func(c *Config) { c.RAMDir = "ram"; c.RAMMax = "1G"; c.RAMMaxFile = "800M" }},
	} {
		cfg := defaultConfig()
		cfg.Users = []userConfig{{Login: "a", Password: "aaaaaaaaaaaa"}}
		c.mod(&cfg)
		if cfg.finish() == nil {
			t.Errorf("accepted %s", c.name)
		}
	}
	cfg = defaultConfig()
	cfg.Users = []userConfig{{Login: "a", Password: "aaaaaaaaaaaa"}}
	cfg.RAMDir, cfg.TempDir = "ram", cfg.DownloadDir
	if err := cfg.finish(); err != nil || cfg.tempDir != "" || cfg.ramMax != 1<<30 || cfg.ramMaxFile != 256<<20 {
		t.Errorf("RAM defaults: %v, temp %q, max %d, file %d", err, cfg.tempDir, cfg.ramMax, cfg.ramMaxFile)
	}
}

func TestEstimate(t *testing.T) {
	video := &JobSpec{TrimStart: -1, TrimEnd: -1}
	merged := &selectionInfo{Duration: 100, RequestedFormats: []formatSize{{Filesize: 9000}, {FilesizeApprox: 1000}}}
	if e := video.estimate(merged); !e.known || e.final != 10000 || e.peak != 20000 {
		t.Errorf("merged video: %+v", e)
	}
	trimmed := &JobSpec{TrimStart: 25, TrimEnd: 75}
	if e := trimmed.estimate(merged); e.final != 5000 || e.peak != 10000 {
		t.Errorf("trimmed video: %+v", e)
	}
	single := &selectionInfo{Duration: 100, Filesize: 10000}
	mp3 := &JobSpec{Audio: true, AudioFormat: "mp3", AudioQuality: "192K", TrimStart: -1, TrimEnd: -1}
	if e := mp3.estimate(single); e.final != 100*192*125 || e.peak != 2*(10000+100*192*125) {
		t.Errorf("mp3: %+v", e)
	}
	if e := video.estimate(&selectionInfo{Duration: 10, TBR: 800}); e.final != 800*125*10 {
		t.Errorf("bitrate fallback: %+v", e)
	}
	for _, si := range []*selectionInfo{{Duration: 100}, {Type: "playlist", Filesize: 5}, nil} {
		if e := video.estimate(si); e.known {
			t.Errorf("estimate should be unknown for %+v", si)
		}
	}
}

func TestAuthenticator(t *testing.T) {
	a := newAuthenticator([]userConfig{{Login: "alice", Password: alicePass}, {Login: "bob", Password: bobPass}})
	cases := []struct {
		login, pass string
		ok          bool
	}{
		{"alice", alicePass, true},
		{"bob", bobPass, true},
		{"alice", bobPass, false},
		{"bob", alicePass, false},
		{"Alice", alicePass, false},
		{"alice", alicePass + "x", false},
		{"", "", false},
	}
	for _, c := range cases {
		user, ok := a.check(c.login, c.pass)
		if ok != c.ok || (ok && user != c.login) {
			t.Errorf("check(%q, ***) = %q, %v; want %v", c.login, user, ok, c.ok)
		}
	}
}

func TestRoutingAndForbidden(t *testing.T) {
	cfg := testConfig(t)
	app := newApp(cfg, newManager(cfg), newProber(cfg))

	for _, p := range []string{
		"/", "/favicon.ico", "/robots.txt", "/yt-dlp", "/alice", "/alice/" + alicePass,
		"/alice/" + alicePass + "/", "/alice/" + alicePass + "/yt-dlpx", "/alice/" + alicePass + "/YT-DLP",
		"/alice/wrong-password-123/yt-dlp", "/bob/" + alicePass + "/yt-dlp", "/ALICE/" + alicePass + "/yt-dlp",
		"//alice/" + alicePass + "/yt-dlp", "/x/alice/" + alicePass + "/yt-dlp",
		"/alice/" + alicePass + "/static/app.js", "/static/app.js",
	} {
		rec := request(app, "GET", p, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", p, rec.Code)
		}
		if rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("GET %s: missing Referrer-Policy", p)
		}
		if strings.Contains(rec.Body.String(), "yt-dlp") {
			t.Errorf("GET %s: 403 body reveals the app", p)
		}
	}

	for _, p := range []string{aliceBase, aliceBase + "/"} {
		rec := request(app, "GET", p, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET dashboard %s = %d", p, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `data-base="`+aliceBase+`"`) || !strings.Contains(body, aliceBase+"/static/app.js?v=") {
			t.Errorf("dashboard does not carry the base path")
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
			t.Errorf("missing CSP: %q", csp)
		}
	}
	for _, p := range []string{"/static/app.js", "/static/app.css", "/static/icon.png"} {
		if rec := request(app, "GET", aliceBase+p, ""); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("GET %s = %d", p, rec.Code)
		}
	}
	if rec := request(app, "GET", aliceBase+"/api/jobs", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"jobs":[]`) {
		t.Errorf("GET api/jobs = %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(app, "GET", aliceBase+"/nope", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown authenticated path = %d, want 404", rec.Code)
	}
	if rec := request(app, "GET", aliceBase+"/api/probe", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET api/probe = %d, want 405", rec.Code)
	}
	// Requests a foreign page could forge are refused.
	if rec := request(app, "POST", aliceBase+"/api/jobs", "", "Content-Type", "text/plain"); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain POST = %d, want 415", rec.Code)
	}
	if rec := request(app, "POST", aliceBase+"/api/jobs", `{"url":"youtu.be/x"}`, "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d, want 403", rec.Code)
	}
}

func TestBruteForceLockout(t *testing.T) {
	cfg := testConfig(t)
	app := newApp(cfg, newManager(cfg), newProber(cfg))
	do := func(path, remote, xff string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = remote
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec.Code
	}
	// Paths that are not shaped like a login (scanners, favicon) don't count.
	for i := 0; i < 50; i++ {
		do("/favicon.ico", "198.51.100.1:1000", "")
	}
	if code := do(aliceBase, "198.51.100.1:1000", ""); code != http.StatusOK {
		t.Fatalf("favicon requests locked the user out: %d", code)
	}
	// Ten wrong passwords lock the address out, even for the right one.
	// A forged X-Forwarded-For must not help (no trusted proxy configured).
	for i := 0; i < 10; i++ {
		do(fmt.Sprintf("/alice/wrong-pass-%04d/yt-dlp", i), "198.51.100.2:1000", fmt.Sprintf("10.0.0.%d", i))
	}
	if code := do(aliceBase, "198.51.100.2:2000", ""); code != http.StatusForbidden {
		t.Errorf("blocked address got %d, want 403", code)
	}
	if code := do(aliceBase, "198.51.100.3:1000", ""); code != http.StatusOK {
		t.Errorf("other address got %d, want 200", code)
	}
	// IPv6 clients are grouped by /64.
	for i := 0; i < 10; i++ {
		do("/alice/wrong-pass-xxxx/yt-dlp", fmt.Sprintf("[2001:db8:1:2::%x]:1000", i+1), "")
	}
	if code := do(aliceBase, "[2001:db8:1:2::ffff]:1000", ""); code != http.StatusForbidden {
		t.Errorf("same /64 got %d, want 403", code)
	}
}

func TestNormalizeURL(t *testing.T) {
	cfg := testConfig(t)
	ok := map[string]string{
		"https://www.youtube.com/watch?v=abc#t=5": "https://www.youtube.com/watch?v=abc",
		"youtu.be/abc":                        "https://youtu.be/abc",
		"  https://m.youtube.com/shorts/x  ":  "https://m.youtube.com/shorts/x",
		"https://music.youtube.com/watch?v=x": "https://music.youtube.com/watch?v=x",
		"HTTPS://YOUTUBE.COM/watch?v=x":       "https://YOUTUBE.COM/watch?v=x",
	}
	for in, want := range ok {
		if got, err := normalizeURL(in, cfg); err != nil || got != want {
			t.Errorf("normalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "-x --exec rm", "--exec=touch /tmp/x", "https://evil.example/x", "https://www.youtube.com.evil.example/",
		"https://notyoutube.com/", "file:///etc/passwd", "javascript:alert(1)", "https://user:pw@youtube.com/",
		"ftp://youtube.com/x", "https://youtube.com/a b", "http://127.0.0.1:8800/", strings.Repeat("a", 3000),
	} {
		if got, err := normalizeURL(in, cfg); err == nil {
			t.Errorf("normalizeURL(%q) accepted as %q", in, got)
		}
	}
}

func TestRequestValidationAndArgs(t *testing.T) {
	cfg := testConfig(t)
	bad := []JobRequest{
		{URL: "https://youtu.be/x", Mode: "shell"},
		{URL: "https://youtu.be/x", VideoFormatID: "137+--exec"},
		{URL: "https://youtu.be/x", VideoFormatID: "137 --exec"},
		{URL: "https://youtu.be/x", AudioFormatID: "251/b[x]"},
		{URL: "https://youtu.be/x", AudioLang: "en]+ba[x"},
		{URL: "https://youtu.be/x", Subtitles: []string{"en,all"}},
		{URL: "https://youtu.be/x", Subtitles: []string{"-en"}},
		{URL: "https://youtu.be/x", AutoSubtitle: ".*"},
		{URL: "https://youtu.be/x", Quality: "1080; rm"},
		{URL: "https://youtu.be/x", Container: "exe"},
		{URL: "https://youtu.be/x", Mode: "audio", AudioFormat: "exe"},
		{URL: "https://youtu.be/x", TrimStart: "1e9"},
		{URL: "https://youtu.be/x", TrimStart: "-5"},
		{URL: "https://youtu.be/x", TrimStart: "1:75"},
		{URL: "https://youtu.be/x", TrimStart: "2:00", TrimEnd: "1:00"},
		{URL: "https://youtu.be/x", Mode: "audio", AudioFormatID: "none"},
	}
	for _, r := range bad {
		if _, err := r.validate(cfg); err == nil {
			t.Errorf("validate accepted %+v", r)
		}
	}

	spec, err := (&JobRequest{URL: "https://www.youtube.com/watch?v=x", Quality: "720", AudioLang: "de",
		Subtitles: []string{"en"}, AutoSubtitle: "de", TrimStart: "1:30", TrimEnd: "2:00.5", SponsorBlock: true}).validate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	args := spec.args(cfg, "/data/job-1", "", "")
	if n := len(args); args[n-2] != "--" || args[n-1] != "https://www.youtube.com/watch?v=x" {
		t.Errorf("URL must come last, after --: %q", args[n-2:])
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--ignore-config", "--no-playlist", "--paths home:/data/job-1",
		"-f bv+ba[language=de]/bv*+ba[language=de]/b[language=de]",
		"-S lang,res:720,vcodec:h264,hdr:sdr,acodec:aac", "--merge-output-format mp4",
		"--write-subs --write-auto-subs --sub-langs en,de --embed-subs", "--download-sections *90-120.5",
		"--sponsorblock-remove sponsor,selfpromo,interaction", "--match-filters !is_live & duration<=?21600",
		"--max-filesize 4294967296",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, "--paths temp:") || strings.Contains(joined, "--load-info-json") {
		t.Errorf("unexpected temp path or info file:\n%s", joined)
	}
	// Downloading from a saved -J result, with a separate work folder.
	args = spec.args(cfg, "/data/job-1", "/fast/job-1", "/fast/job-1/.info.json")
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "--paths temp:/fast/job-1") || !strings.HasSuffix(joined, "--load-info-json /fast/job-1/.info.json") ||
		slices.Contains(args, "--") {
		t.Errorf("info-file args:\n%s", joined)
	}
	info := spec.infoArgs(cfg)
	if n := len(info); !slices.Contains(info, "--dump-single-json") || info[n-2] != "--" || info[n-1] != spec.URL ||
		!strings.Contains(strings.Join(info, " "), "-S lang,res:720") {
		t.Errorf("size-check args: %q", info)
	}

	spec, err = (&JobRequest{URL: "youtu.be/x", Mode: "audio", AudioFormat: "mp3", AudioQuality: "320", EmbedThumbnail: true}).validate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(spec.args(cfg, "/d", "", ""), " ")
	for _, want := range []string{"-f ba/b -x", "--audio-format mp3", "--audio-quality 320K", "--embed-thumbnail"} {
		if !strings.Contains(joined, want) {
			t.Errorf("audio args missing %q:\n%s", want, joined)
		}
	}
	if spec.summary("en") != "Audio · MP3 320k" {
		t.Errorf("summary = %q", spec.summary("en"))
	}

	spec, _ = (&JobRequest{URL: "youtu.be/x", VideoFormatID: "248", AudioFormatID: "251-1", Container: "mkv"}).validate(cfg)
	if got := strings.Join(spec.args(cfg, "/d", "", ""), " "); !strings.Contains(got, "-f 248+251-1 ") || !strings.Contains(got, "--merge-output-format mkv") {
		t.Errorf("expert args: %s", got)
	}
}

func TestParseTimestamp(t *testing.T) {
	for in, want := range map[string]float64{"": -1, "75": 75, "1:15": 75, "1:02:03": 3723, "0:05.5": 5.5} {
		if got, err := parseTimestamp(in); err != nil || got != want {
			t.Errorf("parseTimestamp(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"1:2:3:4", "a", "1.", ".5", "1:60", "NaN", "Inf", "+5", "1e3"} {
		if _, err := parseTimestamp(in); err == nil {
			t.Errorf("parseTimestamp(%q) accepted", in)
		}
	}
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := newLineWriter(func(s string) { got = append(got, s) })
	_, _ = w.Write([]byte("abc\r\nde"))
	_, _ = w.Write([]byte("f\rghi"))
	_, _ = w.Write([]byte("\n" + strings.Repeat("x", 3*maxLineBytes) + "\nend"))
	w.flush()
	if len(got) != 5 || got[0] != "abc" || got[1] != "def" || got[2] != "ghi" || len(got[3]) != maxLineBytes || got[4] != "end" {
		t.Errorf("lines = %q", got)
	}
}

func TestApplyProgress(t *testing.T) {
	j := &Job{}
	j.applyProgress("downloading|512|1024|NA|1000.5|3|NA|NA")
	if j.Percent != 50 || j.Downloaded != 512 || j.Total != 1024 || j.Speed != 1000.5 || j.ETA != 3 || j.Part != 1 {
		t.Errorf("bytes progress: %+v", j)
	}
	j.applyProgress("downloading|10|NA|NA|NA|NA|5|20")
	if j.Percent != 25 || j.ETA != -1 {
		t.Errorf("fragment progress: %+v", j)
	}
	j.applyProgress("downloading|10|NA|200|nan|NA|NA|NA")
	if j.Percent != 5 || j.Speed != 0 {
		t.Errorf("estimate progress: %+v", j)
	}
	j.applyProgress("finished|1024|1024|NA|NA|NA|NA|NA")
	if j.Percent != 100 {
		t.Errorf("finished progress: %+v", j)
	}
	j.applyProgress("garbage")
	if j.Percent != 100 {
		t.Errorf("garbage changed progress")
	}
}

func TestParseProbe(t *testing.T) {
	res, err := parseProbe([]byte(fakeProbeJSON))
	if err != nil {
		t.Fatal(err)
	}
	if res.Title != "Fake vidéo" || res.Duration != 61 || res.Uploader != "Someone" {
		t.Errorf("basic fields: %+v", res)
	}
	if !slices.Equal(res.Heights, []int{1080, 360, 240}) {
		t.Errorf("heights = %v (DRM format must be skipped)", res.Heights)
	}
	if len(res.AudioTracks) != 2 || res.AudioTracks[0].Lang != "en" || !res.AudioTracks[0].Original ||
		res.AudioTracks[0].Label != "English original" || res.AudioTracks[1].Label != "German" {
		t.Errorf("audio tracks = %+v", res.AudioTracks)
	}
	for _, f := range res.VideoFormats {
		if f.ID == "999" || f.ID == "bad id;x" || f.ID == "sb0" {
			t.Errorf("format %q should have been dropped", f.ID)
		}
	}
	if len(res.VideoFormats) != 3 || res.VideoFormats[0].ID != "137" || !res.VideoFormats[2].HasAudio {
		t.Errorf("video formats = %+v", res.VideoFormats)
	}
	if len(res.AudioFormats) != 4 || res.AudioFormats[0].Language != "en" {
		t.Errorf("audio formats = %+v", res.AudioFormats)
	}
	if len(res.Subtitles) != 1 || res.Subtitles[0].Code != "en" || len(res.AutoCaptions) != 1 || res.AutoCaptions[0].Name != "German" {
		t.Errorf("subtitles = %+v / %+v", res.Subtitles, res.AutoCaptions)
	}
	pl, err := parseProbe([]byte(`{"_type":"playlist","id":"PL1","title":"Mix","playlist_count":42,"entries":[{"_type":"url","ie_key":"Youtube","id":"x","url":"https://www.youtube.com/watch?v=x"}]}`))
	if err != nil || !pl.IsPlaylist || pl.PlaylistCount != 42 {
		t.Errorf("playlist: %+v, %v", pl, err)
	}
	if _, err := parseProbe([]byte(`not json`)); err == nil {
		t.Error("accepted garbage")
	}
}

func TestContentDisposition(t *testing.T) {
	got := contentDisposition(`Fake "vidéo"; 100%.mp4`)
	want := `attachment; filename="Fake _vid_o__ 100_.mp4"; filename*=UTF-8''Fake%20%22vid%C3%A9o%22%3B%20100%25.mp4`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// ---- end-to-end with the fake yt-dlp ----

func waitJob(t *testing.T, m *Manager, owner, id string, until func(JobView) bool) JobView {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		for _, v := range m.list(owner, "en").Jobs {
			if v.ID == id && until(v) {
				return v
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %s did not reach the expected state; jobs: %+v", id, m.list(owner, "en").Jobs)
	return JobView{}
}

func submit(t *testing.T, app http.Handler, base, body string) string {
	t.Helper()
	rec := request(app, "POST", base+"/api/jobs", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !jobIDRe.MatchString(resp.ID) {
		t.Fatalf("submit response %s: %v", rec.Body.String(), err)
	}
	return resp.ID
}

func TestJobLifecycle(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	cfg := testConfig(t)
	m := newManager(cfg)
	m.start()
	defer m.shutdown(10 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	// Probe through the API.
	rec := request(app, "POST", aliceBase+"/api/probe", `{"url":"https://www.youtube.com/watch?v=abc123"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"title":"Fake vidéo"`) {
		t.Fatalf("probe: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(app, "POST", aliceBase+"/api/probe", `{"url":"https://evil.example/x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("probe of a foreign host: %d", rec.Code)
	}
	// A video that can't be downloaded at all is 422, so the page doesn't
	// suggest trying anyway; a hiccup that may pass is 502.
	rec = request(app, "POST", aliceBase+"/api/probe", `{"url":"https://youtu.be/fail"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "This video is private.") {
		t.Errorf("failed probe: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(app, "POST", aliceBase+"/api/probe", `{"url":"https://youtu.be/flaky"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "The server could not reach the site. Try again later.") {
		t.Errorf("probe with a network error: %d %s", rec.Code, rec.Body.String())
	}

	id := submit(t, app, aliceBase, `{"url":"https://www.youtube.com/watch?v=abc123","mode":"video","quality":"1080","container":"mp4","embed_metadata":true}`)
	v := waitJob(t, m, "alice", id, func(v JobView) bool { return v.Status == statusFinished })
	if v.FileName != "Fake vidéo.mp4" || v.FileSize != 4000 || v.Title != "Fake vidéo" || v.Part != 1 || v.Parts != 2 || v.ExpiresIn <= 0 {
		t.Errorf("finished job: %+v", v)
	}
	if len(m.list("bob", "en").Jobs) != 0 {
		t.Error("bob can see alice's jobs")
	}

	rec = request(app, "GET", aliceBase+"/api/jobs/"+id+"/file", "")
	if rec.Code != http.StatusOK || rec.Body.Len() != 4000 {
		t.Fatalf("file: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "filename*=UTF-8''Fake%20vid%C3%A9o.mp4") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q", ct)
	}
	rec = request(app, "GET", aliceBase+"/api/jobs/"+id+"/file", "", "Range", "bytes=100-199")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 {
		t.Errorf("range request: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if rec = request(app, "GET", bobBase+"/api/jobs/"+id+"/file", ""); rec.Code != http.StatusNotFound {
		t.Errorf("bob downloading alice's file: %d", rec.Code)
	}
	rec = request(app, "GET", aliceBase+"/api/jobs/"+id+"/log", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Destination: Fake vid") || strings.Contains(rec.Body.String(), cfg.downloadDir) {
		t.Errorf("log should show paths relative to the job folder: %s", rec.Body.String())
	}

	dir := filepath.Join(cfg.downloadDir, "job-"+id)
	if rec = request(app, "POST", bobBase+"/api/jobs/"+id+"/delete", "{}"); rec.Code != http.StatusNotFound {
		t.Errorf("bob deleting alice's job: %d", rec.Code)
	}
	if rec = request(app, "POST", aliceBase+"/api/jobs/"+id+"/delete", "{}"); rec.Code != http.StatusNoContent {
		t.Errorf("delete: %d", rec.Code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("job folder still exists after delete: %v", err)
	}

	// yt-dlp errors are shown without the "ERROR: [youtube] id:" noise.
	id = submit(t, app, aliceBase, `{"url":"https://youtu.be/fail"}`)
	v = waitJob(t, m, "alice", id, func(v JobView) bool { return v.Status == statusFailed })
	if v.Error != "This video is private." {
		t.Errorf("error = %q", v.Error)
	}
	id = submit(t, app, aliceBase, `{"url":"https://youtu.be/nofile"}`)
	v = waitJob(t, m, "alice", id, func(v JobView) bool { return v.Status == statusFailed })
	if !strings.Contains(v.Error, "live streams") {
		t.Errorf("skipped video error = %q", v.Error)
	}
}

func TestCancelKillsDownload(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	cfg := testConfig(t)
	cfg.MaxConcurrentDownloads = 1
	cfg.MaxActiveJobsPerUser = 2
	m := newManager(cfg)
	m.start()
	defer m.shutdown(10 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	slow := submit(t, app, aliceBase, `{"url":"https://youtu.be/slow1"}`)
	queued := submit(t, app, aliceBase, `{"url":"https://youtu.be/slow2"}`)
	if rec := request(app, "POST", aliceBase+"/api/jobs", `{"url":"https://youtu.be/slow3"}`); rec.Code != http.StatusTooManyRequests {
		t.Errorf("third active job: %d, want 429", rec.Code)
	}
	waitJob(t, m, "alice", slow, func(v JobView) bool { return v.Status == statusRunning && v.Percent >= 0 && v.Speed > 0 })
	if v := waitJob(t, m, "alice", queued, func(v JobView) bool { return true }); v.Status != statusQueued || v.QueuePos != 1 {
		t.Errorf("second job should wait in line: %+v", v)
	}

	// Canceling a queued job takes it out of the line without running it.
	if rec := request(app, "POST", aliceBase+"/api/jobs/"+queued+"/cancel", "{}"); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel queued: %d", rec.Code)
	}
	waitJob(t, m, "alice", queued, func(v JobView) bool { return v.Status == statusCanceled })

	start := time.Now()
	if rec := request(app, "POST", aliceBase+"/api/jobs/"+slow+"/cancel", "{}"); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel running: %d", rec.Code)
	}
	waitJob(t, m, "alice", slow, func(v JobView) bool { return v.Status == statusCanceled })
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("cancel took %s; the process was not killed", took)
	}
	if _, err := os.Stat(filepath.Join(cfg.downloadDir, "job-"+slow)); !os.IsNotExist(err) {
		t.Errorf("canceled job folder still exists: %v", err)
	}
}

// ---- RAM cache and temp_dir ----

func ramTestConfig(t *testing.T, ramMax, ramMaxFile int64) *Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.ramDir = t.TempDir()
	cfg.ramMax, cfg.ramMaxFile = ramMax, ramMaxFile
	old := ramSlack
	ramSlack = 1000
	t.Cleanup(func() { ramSlack = old })
	return cfg
}

func jobStorage(m *Manager, id string) (home string, inRAM bool, ramUsed int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[id]; j != nil {
		home, inRAM = j.home, j.inRAM
	}
	return home, inRAM, m.ramUsed
}

func jobLog(t *testing.T, app http.Handler, base, id string) string {
	t.Helper()
	return request(app, "GET", base+"/api/jobs/"+id+"/log", "").Body.String()
}

func finished(v JobView) bool { return v.Status == statusFinished || v.Status == statusFailed }

func TestRAMStorage(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	cfg := ramTestConfig(t, 4<<20, 512<<10)
	cfg.tempDir = t.TempDir()
	m := newManager(cfg)
	m.start()
	defer m.shutdown(10 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	// Small: downloaded, processed and kept in RAM.
	small := submit(t, app, aliceBase, `{"url":"https://youtu.be/small1"}`)
	if v := waitJob(t, m, "alice", small, finished); v.Status != statusFinished || v.FileSize != 4000 {
		t.Fatalf("small job: %+v", v)
	}
	home, inRAM, used := jobStorage(m, small)
	if !inRAM || filepath.Dir(home) != cfg.ramDir || used != 4000 {
		t.Errorf("small job should stay in RAM: home %s, inRAM %v, RAM used %d", home, inRAM, used)
	}
	if rec := request(app, "GET", aliceBase+"/api/jobs/"+small+"/file", ""); rec.Code != http.StatusOK || rec.Body.Len() != 4000 {
		t.Errorf("serving from RAM: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if l := jobLog(t, app, aliceBase, small); !strings.Contains(l, "working in RAM") {
		t.Errorf("log should say where the job ran: %s", l)
	}
	if l := request(app, "GET", aliceBase+"/api/jobs", "").Body.String(); !strings.Contains(l, `"ram_used":4000`) {
		t.Errorf("job list should report RAM use: %s", l)
	}

	// Mid-size: processed in RAM, then saved to disk.
	mid := submit(t, app, aliceBase, `{"url":"https://youtu.be/mid1"}`)
	if v := waitJob(t, m, "alice", mid, finished); v.Status != statusFinished || v.FileSize != 600_000 {
		t.Fatalf("mid job: %+v", v)
	}
	home, inRAM, used = jobStorage(m, mid)
	if inRAM || filepath.Dir(home) != cfg.downloadDir || used != 4000 {
		t.Errorf("mid job should end on disk with its RAM released: home %s, inRAM %v, RAM used %d", home, inRAM, used)
	}
	if _, err := os.Stat(filepath.Join(cfg.ramDir, "job-"+mid)); !os.IsNotExist(err) {
		t.Errorf("RAM work folder of the mid job still exists: %v", err)
	}
	if l := jobLog(t, app, aliceBase, mid); !strings.Contains(l, "in RAM, then saved to disk") || !strings.Contains(l, "[MoveFiles]") {
		t.Errorf("mid job log: %s", l)
	}

	// Big: on disk, with partial files in temp_dir.
	big := submit(t, app, aliceBase, `{"url":"https://youtu.be/big1"}`)
	if v := waitJob(t, m, "alice", big, finished); v.Status != statusFinished {
		t.Fatalf("big job: %+v", v)
	}
	home, inRAM, _ = jobStorage(m, big)
	if inRAM || filepath.Dir(home) != cfg.downloadDir {
		t.Errorf("big job should be on disk: home %s", home)
	}
	if l := jobLog(t, app, aliceBase, big); !strings.Contains(l, "too big for the RAM cache") || !strings.Contains(l, "[MoveFiles]") {
		t.Errorf("big job should use temp_dir: %s", l)
	}
	if _, err := os.Stat(filepath.Join(cfg.tempDir, "job-"+big)); !os.IsNotExist(err) {
		t.Errorf("temp folder of the big job still exists: %v", err)
	}

	// Removing the RAM job releases its share of the budget.
	request(app, "POST", aliceBase+"/api/jobs/"+small+"/delete", "{}")
	if _, _, used = jobStorage(m, small); used != 0 {
		t.Errorf("RAM used after delete: %d", used)
	}
	if _, err := os.Stat(filepath.Join(cfg.ramDir, "job-"+small)); !os.IsNotExist(err) {
		t.Errorf("RAM folder still exists after delete: %v", err)
	}
}

func TestRAMOverflowFallsBackToDisk(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	cfg := ramTestConfig(t, 2<<20, 1<<20)
	m := newManager(cfg)
	m.start()
	defer m.shutdown(10 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	// Announces 4 KB, then writes 8 MB: stopped in RAM, finished on disk.
	id := submit(t, app, aliceBase, `{"url":"https://youtu.be/liar1"}`)
	v := waitJob(t, m, "alice", id, finished)
	if v.Status != statusFinished || v.FileSize < 8<<20-100 {
		t.Fatalf("job: %+v", v)
	}
	home, inRAM, used := jobStorage(m, id)
	if inRAM || filepath.Dir(home) != cfg.downloadDir || used != 0 {
		t.Errorf("should have finished on disk with no RAM held: home %s, inRAM %v, RAM used %d", home, inRAM, used)
	}
	if l := jobLog(t, app, aliceBase, id); !strings.Contains(l, "starting again on disk") {
		t.Errorf("log should mention the fallback: %s", l)
	}
	if _, err := os.Stat(filepath.Join(cfg.ramDir, "job-"+id)); !os.IsNotExist(err) {
		t.Errorf("RAM folder still exists: %v", err)
	}

	// Too quick for the watchdog: the finished file is moved to disk instead.
	id = submit(t, app, aliceBase, `{"url":"https://youtu.be/quickliar"}`)
	if v := waitJob(t, m, "alice", id, finished); v.Status != statusFinished {
		t.Fatalf("quick job: %+v", v)
	}
	home, inRAM, used = jobStorage(m, id)
	if inRAM || filepath.Dir(home) != cfg.downloadDir || used != 0 {
		t.Errorf("quick job should be on disk with no RAM held: home %s, inRAM %v, RAM used %d", home, inRAM, used)
	}
	if l := jobLog(t, app, aliceBase, id); !strings.Contains(l, "saved it to disk") {
		t.Errorf("log should mention the move to disk: %s", l)
	}
	if rec := request(app, "GET", aliceBase+"/api/jobs/"+id+"/file", ""); rec.Code != http.StatusOK || rec.Body.Len() < 8<<20-100 {
		t.Errorf("file after the move: %d, %d bytes", rec.Code, rec.Body.Len())
	}
}

func TestRAMDropsDownloadedFilesFirst(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	// Each job holds about 9.2 KB while running (2*4000 + the saved video info + 1000) and 4000 after.
	cfg := ramTestConfig(t, 12000, 6000)
	m := newManager(cfg)
	m.start()
	defer m.shutdown(10 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	a := submit(t, app, aliceBase, `{"url":"https://youtu.be/a"}`)
	waitJob(t, m, "alice", a, finished)
	if _, inRAM, _ := jobStorage(m, a); !inRAM {
		t.Fatal("first job should be in RAM")
	}
	// Not downloaded by its owner yet, so it is not dropped: B goes to disk.
	b := submit(t, app, aliceBase, `{"url":"https://youtu.be/b"}`)
	waitJob(t, m, "alice", b, finished)
	if _, inRAM, _ := jobStorage(m, b); inRAM {
		t.Error("second job should have gone to disk while RAM holds an unsaved file")
	}
	if l := jobLog(t, app, aliceBase, b); !strings.Contains(l, "the RAM cache is busy") {
		t.Errorf("log: %s", l)
	}
	// Once alice has saved A, it makes room for C.
	if rec := request(app, "GET", aliceBase+"/api/jobs/"+a+"/file", ""); rec.Code != http.StatusOK {
		t.Fatalf("download A: %d", rec.Code)
	}
	c := submit(t, app, aliceBase, `{"url":"https://youtu.be/c"}`)
	waitJob(t, m, "alice", c, finished)
	if _, inRAM, used := jobStorage(m, c); !inRAM || used != 4000 {
		t.Errorf("third job should be in RAM (used %d)", used)
	}
	for _, v := range m.list("alice", "en").Jobs {
		if v.ID == a {
			t.Error("the saved RAM file should have been dropped")
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.ramDir, "job-"+a)); !os.IsNotExist(err) {
		t.Errorf("dropped job folder still exists: %v", err)
	}
}

// Canceling must also kill what yt-dlp started (ffmpeg, deno), otherwise
// those keep eating memory and CPU.
func TestCancelKillsChildProcesses(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("YTDLP_WEB_PIDFILE", pidFile)
	cfg := testConfig(t)
	m := newManager(cfg)
	m.start()
	defer m.shutdown(10 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	id := submit(t, app, aliceBase, `{"url":"https://youtu.be/slowspawn"}`)
	waitJob(t, m, "alice", id, func(v JobView) bool { return v.Status == statusRunning && v.Percent >= 0 })
	data, err := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || !processAlive(pid) {
		t.Fatalf("child process did not start (pid %d, %v)", pid, err)
	}
	if rec := request(app, "POST", aliceBase+"/api/jobs/"+id+"/cancel", "{}"); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", rec.Code)
	}
	waitJob(t, m, "alice", id, func(v JobView) bool { return v.Status == statusCanceled })
	for deadline := time.Now().Add(5 * time.Second); processAlive(pid) && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	if processAlive(pid) {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
		t.Fatal("the child process survived the cancel")
	}
}

func TestCgroupMemoryLimit(t *testing.T) {
	root := t.TempDir()
	write := func(rel, v string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const self = "0::/system.slice/yt-dlp-web.service\n"
	write("system.slice/memory.max", "max")
	write("system.slice/memory.high", "max")
	write("system.slice/yt-dlp-web.service/memory.max", "1073741824")
	write("system.slice/yt-dlp-web.service/memory.high", "805306368")
	if got := cgroupLimitFrom(self, root); got != 805306368 {
		t.Errorf("service limits: got %d", got)
	}
	write("system.slice/memory.max", "500000000") // a tighter parent wins
	if got := cgroupLimitFrom(self, root); got != 500000000 {
		t.Errorf("parent limit: got %d", got)
	}
	write("memory.max", "max") // a container's own root
	for _, c := range []struct {
		proc string
		want int64
	}{
		{"0::/\n", 0},
		{"0::/user.slice/none.scope\n", 0},
		{"12:memory:/system.slice/yt-dlp-web.service\n", 0}, // cgroup v1
		{"0::/../../etc\n", 0},
		{"", 0},
	} {
		if got := cgroupLimitFrom(c.proc, root); got != c.want {
			t.Errorf("%q: got %d, want %d", c.proc, got, c.want)
		}
	}
}

func TestFitRAMToMemoryLimit(t *testing.T) {
	ram := func(ramMax, ramMaxFile string) *Config {
		cfg := testConfig(t)
		cfg.RAMDir, cfg.RAMMax, cfg.RAMMaxFile = t.TempDir(), ramMax, ramMaxFile
		if err := cfg.finish(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	const mb = 1 << 20
	for _, c := range []struct {
		name, ramMax, ramMaxFile string
		limit                    int64
		wantMax, wantFile        int64 // wantMax 0 = cache disabled
	}{
		{"no limit", "1G", "", 0, 1024 * mb, 256 * mb},
		{"fits", "1G", "", 1792 * mb, 1024 * mb, 256 * mb},
		{"lowered, default file size", "1G", "", 768 * mb, 256 * mb, 64 * mb},
		{"lowered, file size capped", "1G", "200M", 768 * mb, 256 * mb, 128 * mb},
		{"lowered, file size kept", "1G", "50M", 768 * mb, 256 * mb, 50 * mb},
		{"no room", "64M", "", 520 * mb, 0, 0},
	} {
		cfg := ram(c.ramMax, c.ramMaxFile)
		fitRAMToMemoryLimit(cfg, c.limit)
		if c.wantMax == 0 {
			if cfg.ramDir != "" {
				t.Errorf("%s: the RAM cache should be off", c.name)
			}
			continue
		}
		if cfg.ramDir == "" || cfg.ramMax != c.wantMax || cfg.ramMaxFile != c.wantFile {
			t.Errorf("%s: dir %q, ram_max %d, ram_max_file %d; want %d, %d",
				c.name, cfg.ramDir, cfg.ramMax, cfg.ramMaxFile, c.wantMax, c.wantFile)
		}
	}
}
