package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakePostJSON is what yt-dlp prints for an Instagram carousel with
// --ignore-errors: the photo in the middle failed and became null.
const fakePostJSON = `{"_type":"playlist","id":"P2","title":"Post by someone","uploader":"Someone","extractor_key":"Instagram",
"playlist_count":3,"requested_entries":[1,2,3],"entries":[
 {"id":"V1","title":"Video by someone","duration":12.5,"playlist_index":1,"thumbnail":"https://example.com/v1.jpg",
  "formats":[{"format_id":"dash-1v","ext":"mp4","vcodec":"avc1","acodec":"none","width":640,"height":640,"tbr":800},
             {"format_id":"dash-1a","ext":"m4a","vcodec":"none","acodec":"mp4a.40.2","abr":128}]},
 null,
 {"id":"V3","title":"Video by someone","playlist_index":3,"thumbnail":"https://example.com/v3.jpg",
  "formats":[{"format_id":"1","ext":"mp4","width":720,"height":1280}]}
]}`

func TestSiteLinks(t *testing.T) {
	cfg := testConfig(t)
	for _, u := range []string{
		"https://www.tiktok.com/@someone/video/7059698374567611694",
		"https://vm.tiktok.com/ZTR45GpSF/",
		"https://www.instagram.com/reel/Chunk8-jurw/",
		"instagram.com/p/BQ0eAlwhDrw/",
	} {
		if _, err := normalizeURL(u, cfg); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"https://nottiktok.com/x", "https://instagram.com.evil.example/p/x"} {
		if _, err := normalizeURL(u, cfg); err == nil {
			t.Errorf("%s accepted", u)
		}
	}

	if got := orList("en", cfg.siteNames()); got != "YouTube, TikTok or Instagram" {
		t.Errorf("en: %q", got)
	}
	if got := orList("ru", cfg.siteNames()); got != "YouTube, TikTok или Instagram" {
		t.Errorf("ru: %q", got)
	}
	cfg.allowedHosts = []string{"m.youtube.com", "example.org"}
	if got := orList("en", cfg.siteNames()); got != "YouTube or example.org" {
		t.Errorf("custom hosts: %q", got)
	}
	cfg.allowAllHosts = true
	if got := cfg.siteNames(); got != nil {
		t.Errorf("any site allowed: %v", got)
	}
}

func TestParsePost(t *testing.T) {
	res, err := parseProbe([]byte(fakePostJSON))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsPlaylist || len(res.Items) != 3 || res.Site != "instagram" || res.Thumbnail != "https://example.com/v1.jpg" {
		t.Fatalf("post: %+v", res)
	}
	first, photo, last := res.Items[0], res.Items[1], res.Items[2]
	if first.Index != 1 || first.Duration != 12.5 || len(first.VideoFormats) != 1 || len(first.AudioFormats) != 1 ||
		!slices.Equal(first.Heights, []int{640}) {
		t.Errorf("first item: %+v", first)
	}
	if photo.Index != 2 || hasMedia(photo) {
		t.Errorf("the photo: %+v", photo)
	}
	if last.Index != 3 || len(last.VideoFormats) != 1 || !last.VideoFormats[0].HasAudio || last.Heights[0] != 720 {
		t.Errorf("last item: %+v", last)
	}

	if _, err := parseProbe([]byte(`{"_type":"playlist","id":"P0","entries":[null,null],"requested_entries":[1,2]}`)); !errors.Is(err, errPostWithoutVideo) {
		t.Errorf("a post of photos: %v", err)
	}

	// For one item, -J prints a playlist around it; the download loads the item itself.
	single := []byte(`{"_type":"playlist","id":"P2","requested_entries":[3],"entries":[{"id":"V3","requested_formats":[{"filesize":1000}]}]}`)
	if got := string(onlyEntry(single)); got != `{"id":"V3","requested_formats":[{"filesize":1000}]}` {
		t.Errorf("onlyEntry: %s", got)
	}
	for _, s := range []string{`{"id":"V1","formats":[]}`, `{"_type":"playlist","entries":[null]}`, `not json`} {
		if got := string(onlyEntry([]byte(s))); got != s {
			t.Errorf("onlyEntry(%s) = %s", s, got)
		}
	}
}

func TestPostItemArgs(t *testing.T) {
	cfg := testConfig(t)
	for _, item := range []int{-1, maxPostItems + 1} {
		if _, err := (&JobRequest{URL: "https://www.instagram.com/p/x/", Item: item}).validate(cfg); err == nil {
			t.Errorf("item %d accepted", item)
		}
	}
	spec, err := (&JobRequest{URL: "https://www.instagram.com/p/x/", Item: 3}).validate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{spec.args(cfg, "/d", "", ""), spec.infoArgs(cfg)} {
		if i := slices.Index(args, "--playlist-items"); i < 0 || args[i+1] != "3" {
			t.Errorf("--playlist-items 3 missing: %q", args)
		}
	}
	if got := spec.summary("en"); got != "Video · best quality · MP4 · item 3" {
		t.Errorf("summary %q", got)
	}
	if got := spec.summary("ru"); got != "Видео · лучшее качество · MP4 · №3 в посте" {
		t.Errorf("summary %q", got)
	}
}

func TestSiteErrors(t *testing.T) {
	for raw, want := range map[string]string{
		"Instagram sent an empty media response. Check if this post is accessible in your browser without being logged-in. If it is not, then use --cookies-from-browser or --cookies for the authentication.": "The site wants a signed-in account for this. Ask the server owner to set up cookies.",
		"The webpage request was redirected to the login page. You have exceeded the rate-limit for accessing posts anonymously":                                                                               "The site wants a signed-in account for this. Ask the server owner to set up cookies.",
		"There is no video in this post":                                                    "This post has no video.",
		"Your IP address is blocked from accessing this post":                               "The site blocks the server's IP address. Try again later.",
		"You do not have permission to view this post. Log into an account that has access": "This video is private.",
		"This post may not be comfortable for some audiences. Log in for access":            "This video is only shown to signed-in adults.",
		"Video not available, status code 10231":                                            "This video is unavailable.",
		"Unsupported URL: https://www.tiktok.com/@someone/photo/7329431232093736222":        "TikTok photo posts can't be downloaded.",
		"Unsupported URL: https://www.tiktok.com/?_r=1":                                     "This link is not supported.",
		"Sign in to confirm you’re not a bot. Use --cookies-from-browser or --cookies":      "YouTube wants the server to confirm it is not a bot. Try again later.",
		"Something new and odd":                                                             "Something new and odd",
	} {
		if got := rawMsg(raw).In("en"); got != want {
			t.Errorf("%q:\n got %q\nwant %q", raw, got, want)
		}
	}

	// Trying again won't help a photo post, but may help after a rate limit.
	for raw, want := range map[string]bool{
		"Unsupported URL: https://www.tiktok.com/@someone/photo/7329431232093736222": true,
		"There is no video in this post":                                             true,
		"HTTP Error 429: Too Many Requests":                                          false,
		"Requested content is not available, rate-limit reached or login required":   false,
		"Something new and odd":                                                      false,
	} {
		if got := rawMsg(raw).final(); got != want {
			t.Errorf("%q final = %v", raw, got)
		}
	}
	if M("This video is private.").final() {
		t.Error("the server's own message counts as yt-dlp's")
	}
}

func TestPostThroughTheDashboard(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	cfg := testConfig(t)
	m := newManager(cfg)
	m.start()
	defer m.shutdown(5 * time.Second)
	app := newApp(cfg, m, newProber(cfg))

	// A carousel comes back with its items even though yt-dlp failed on the photo.
	rec := request(app, "POST", aliceBase+"/api/probe", `{"url":"https://www.instagram.com/p/post1/"}`)
	var res ProbeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("probe: %d %s", rec.Code, rec.Body)
	}
	if len(res.Items) != 3 || res.Items[2].Index != 3 || res.Site != "instagram" {
		t.Errorf("post: %+v", res)
	}
	rec = request(app, "POST", aliceBase+"/api/probe", `{"url":"https://www.instagram.com/p/photos1/"}`,
		"Cookie", langCookie+"=ru")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "В этом посте нет видео.") {
		t.Errorf("a post of photos: %d %s", rec.Code, rec.Body)
	}

	// The page names the allowed sites.
	if body := request(app, "GET", aliceBase, "").Body.String(); !strings.Contains(body, `placeholder="Paste a link from YouTube, TikTok or Instagram"`) {
		t.Error("the link box does not name the sites")
	}

	id := submit(t, app, aliceBase, `{"url":"https://www.instagram.com/p/post1/","item":3}`)
	if v := waitJob(t, m, "alice", id, finished); v.Status != statusFinished || !strings.HasSuffix(v.Summary, "· item 3") {
		t.Errorf("job: %+v", v)
	}
}
