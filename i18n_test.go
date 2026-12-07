package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	templateTextRe = regexp.MustCompile(`\{\{\s*\.T\s+("(?:[^"\\]|\\.)*")`)
	scriptTextRe   = regexp.MustCompile(`\b([tN])\(\s*'((?:[^'\\]|\\.)*)'`)
	scriptMarkRe   = regexp.MustCompile(`\bN\(\s*[^'\s]`)
	placeholderRe  = regexp.MustCompile(`\{(\w+)(\|[^}]*)?\}`)
)

// usedTexts collects the English texts marked for translation: M("...") and
// N("...") in the Go code, {{.T "..."}} in the page and t('...') or N('...')
// in its script.
func usedTexts(t *testing.T) map[string]bool {
	t.Helper()
	used := map[string]bool{}
	fset := token.NewFileSet()
	names, _ := filepath.Glob("*.go")
	if len(names) == 0 {
		t.Skip("no Go sources in the working directory (go test runs in the package folder)")
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || (id.Name != "M" && id.Name != "N") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Errorf("%s: M and N take a string literal, so the catalog test can find it", fset.Position(call.Pos()))
				return true
			}
			s, _ := strconv.Unquote(lit.Value)
			used[s] = true
			return true
		})
	}

	page, _ := webFS.ReadFile("web/index.html")
	for _, m := range templateTextRe.FindAllSubmatch(page, -1) {
		s, err := strconv.Unquote(string(m[1]))
		if err != nil {
			t.Errorf("index.html: %s: %v", m[1], err)
		}
		used[s] = true
	}

	script, _ := webFS.ReadFile("web/app.js")
	for _, m := range scriptTextRe.FindAllSubmatch(script, -1) {
		s := strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(string(m[2]))
		used[s] = true
	}
	for _, m := range scriptMarkRe.FindAll(script, -1) {
		t.Errorf("app.js: %q: N takes a string literal", m)
	}
	return used
}

func placeholders(s string) (names []string, plurals map[string]int) {
	plurals = map[string]int{}
	for _, m := range placeholderRe.FindAllStringSubmatch(s, -1) {
		if !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
		if m[2] != "" {
			plurals[m[1]] = strings.Count(m[2], "|")
		}
	}
	slices.Sort(names)
	return names, plurals
}

func TestCatalogs(t *testing.T) {
	used := usedTexts(t)
	if len(used) < 100 {
		t.Fatalf("found only %d texts; is the scanner broken?", len(used))
	}
	for text := range used {
		if _, plurals := placeholders(text); len(plurals) > 0 {
			for name, n := range plurals {
				if n != 2 {
					t.Errorf("%q: English plural {%s|...} needs 2 forms", text, name)
				}
			}
		}
	}
	forms := map[string]int{"ru": 3}
	for _, l := range languages {
		if l.Code == defaultLang {
			continue
		}
		data, err := webFS.ReadFile("web/lang/" + l.Code + ".json")
		if err != nil {
			t.Fatal(err)
		}
		// encoding/json keeps the last of duplicate keys without a word.
		dec := json.NewDecoder(bytes.NewReader(data))
		seen := map[string]bool{}
		if _, err := dec.Token(); err != nil {
			t.Fatal(err)
		}
		for dec.More() {
			key, _ := dec.Token()
			var v string
			if err := dec.Decode(&v); err != nil {
				t.Fatalf("%s.json: %v", l.Code, err)
			}
			if seen[key.(string)] {
				t.Errorf("%s.json: %q appears twice", l.Code, key)
			}
			seen[key.(string)] = true
		}

		cat := catalogs[l.Code]
		var missing, stale []string
		for text := range used {
			tr, ok := cat[text]
			if !ok || strings.TrimSpace(tr) == "" {
				missing = append(missing, text)
				continue
			}
			wantNames, _ := placeholders(text)
			gotNames, plurals := placeholders(tr)
			if !slices.Equal(wantNames, gotNames) {
				t.Errorf("%s.json: %q uses placeholders %v, the English text %v", l.Code, tr, gotNames, wantNames)
			}
			for name, n := range plurals {
				if n != forms[l.Code] {
					t.Errorf("%s.json: %q: {%s|...} needs %d forms", l.Code, tr, name, forms[l.Code])
				}
			}
		}
		for text := range cat {
			if !used[text] {
				stale = append(stale, text)
			}
		}
		slices.Sort(missing)
		slices.Sort(stale)
		for _, s := range missing {
			t.Errorf("%s.json: no translation for %q", l.Code, s)
		}
		for _, s := range stale {
			t.Errorf("%s.json: %q is not used anywhere", l.Code, s)
		}
	}
}

func TestTranslate(t *testing.T) {
	for _, c := range []struct {
		lang, text string
		args       []any
		want       string
	}{
		{"en", "{n} {n|day|days}", []any{"n", 1}, "1 day"},
		{"en", "{n} {n|day|days}", []any{"n", 2}, "2 days"},
		{"en", "links from {host} are not allowed on this server", []any{"host", "example.org"}, "links from example.org are not allowed on this server"},
		{"en", "start time: {problem}", []any{"problem", M("use a time like 75, 1:15 or 1:02:03")}, "start time: use a time like 75, 1:15 or 1:02:03"},
		{"en", "{missing} stays", nil, "{missing} stays"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 1}, "1 час"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 3}, "3 часа"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 5}, "5 часов"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 11}, "11 часов"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 12}, "12 часов"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 21}, "21 час"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 22}, "22 часа"},
		{"ru", "{n} {n|hour|hours}", []any{"n", 111}, "111 часов"},
		{"ru", "{n} {n|day|days}", []any{"n", int64(2)}, "2 дня"},
		{"ru", "start time: {problem}", []any{"problem", M("use a time like 75, 1:15 or 1:02:03")}, "время начала: укажите время в виде 75, 1:15 или 1:02:03"},
		{"ru", "not in the catalog", nil, "not in the catalog"},
	} {
		if got := tr(c.lang, c.text, c.args...); got != c.want {
			t.Errorf("tr(%s, %q) = %q, want %q", c.lang, c.text, got, c.want)
		}
	}
	for _, c := range []struct {
		lang string
		arg  any
		want string
	}{
		{"en", size(1536 << 20), "1.5 GB"},
		{"ru", size(1536 << 20), "1,5 ГБ"},
		{"ru", size(4 << 30), "4 ГБ"},
		{"ru", size(0), "0 Б"},
		{"en", span(6 * time.Hour), "6 hours"},
		{"ru", span(6 * time.Hour), "6 часов"},
		{"ru", span(24 * time.Hour), "1 день"},
		{"ru", span(90 * time.Minute), "90 минут"},
	} {
		if got := argText(c.lang, c.arg); got != c.want {
			t.Errorf("argText(%s, %v) = %q, want %q", c.lang, c.arg, got, c.want)
		}
	}

	// yt-dlp's own errors: English as they are, known ones explained in Russian.
	private := rawMsg("Video unavailable. This video is private")
	if got := private.In("en"); got != "Video unavailable. This video is private" {
		t.Errorf("en: %q", got)
	}
	if got := private.In("ru"); got != "Это видео закрыто (приватное)." {
		t.Errorf("ru: %q", got)
	}
	if got := rawMsg("Something new and odd").In("ru"); got != "Something new and odd" {
		t.Errorf("unknown error: %q", got)
	}
}

func TestRequestLang(t *testing.T) {
	for _, c := range []struct {
		cookie, accept, want string
	}{
		{"", "", "en"},
		{"", "ru-RU,ru;q=0.9,en-US;q=0.8,en;q=0.7", "ru"},
		{"", "en-US,en;q=0.9,ru;q=0.8", "en"},
		{"", "de-DE,de;q=0.9", "en"},
		{"", "uk, ru;q=0.8", "ru"},
		{"en", "ru", "en"},
		{"ru", "en-US", "ru"},
		{"xx", "ru", "ru"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if c.accept != "" {
			r.Header.Set("Accept-Language", c.accept)
		}
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookie, Value: c.cookie})
		}
		if got := requestLang(r); got != c.want {
			t.Errorf("cookie %q, Accept-Language %q: got %s, want %s", c.cookie, c.accept, got, c.want)
		}
	}
}

var catalogBlockRe = regexp.MustCompile(`(?s)<script type="application/json" id="i18n">(.*?)</script>`)

func TestRussianPageAndAPI(t *testing.T) {
	t.Setenv("YTDLP_WEB_FAKE", "1")
	cfg := testConfig(t)
	m := newManager(cfg)
	m.start()
	defer m.shutdown(5 * time.Second)
	app := newApp(cfg, m, newProber(cfg))
	ru := []string{"Cookie", langCookie + "=ru"}

	pageCatalog := func(body string) map[string]string {
		t.Helper()
		block := catalogBlockRe.FindStringSubmatch(body)
		if block == nil {
			t.Fatal("no catalog in the page")
		}
		var cat map[string]string
		if err := json.Unmarshal([]byte(block[1]), &cat); err != nil {
			t.Fatalf("catalog in the page: %v: %s", err, block[1])
		}
		return cat
	}

	// The page in Russian: chosen on the page (cookie) or by the browser.
	for _, hdr := range [][]string{ru, {"Accept-Language", "ru-RU,ru;q=0.9,en;q=0.8"}} {
		body := request(app, "GET", aliceBase, "", hdr...).Body.String()
		for _, want := range []string{
			`<html lang="ru">`, "<h1 id=\"new-title\">Скачать видео</h1>", `placeholder="например, 1:30"`,
			"Готовые файлы хранятся на сервере 1 день. Максимальный размер файла: 4 ГБ.",
			`aria-pressed="true">RU</button>`, `aria-pressed="false">EN</button>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%v: the page lacks %q", hdr, want)
			}
		}
		if cat := pageCatalog(body); cat["Cancel"] != "Отменить" || len(cat) != len(catalogs["ru"]) {
			t.Errorf("the page's catalog has %d entries, Cancel = %q", len(cat), cat["Cancel"])
		}
	}
	en := request(app, "GET", aliceBase, "", "Accept-Language", "de-DE").Body.String()
	if !strings.Contains(en, `<html lang="en">`) || !strings.Contains(en, "Download a video") || len(pageCatalog(en)) != 0 {
		t.Error("a German browser should get the English page without a catalog")
	}

	// Errors from the API.
	rec := request(app, "POST", aliceBase+"/api/probe", `{"url":"https://example.com/x"}`, ru...)
	if !strings.Contains(rec.Body.String(), "ссылки с example.com на этом сервере не разрешены") {
		t.Errorf("probe error: %d %s", rec.Code, rec.Body)
	}
	rec = request(app, "POST", aliceBase+"/api/jobs", `{"url":"https://youtu.be/abc","trim_start":"9:99"}`, ru...)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "время начала: укажите время в виде 75, 1:15 или 1:02:03") {
		t.Errorf("trim error: %d %s", rec.Code, rec.Body)
	}

	// Jobs: summary and errors in the visitor's language; yt-dlp's errors
	// stay as they are in English and are explained in Russian.
	ok := submit(t, app, aliceBase, `{"url":"https://youtu.be/ok1","mode":"audio","audio_format":"mp3","audio_quality":"320","trim_start":"1:00"}`)
	bad := submit(t, app, aliceBase, `{"url":"https://youtu.be/fail1"}`)
	waitJob(t, m, "alice", ok, finished)
	waitJob(t, m, "alice", bad, finished)
	views := func(hdr ...string) map[string]JobView {
		var list JobList
		if err := json.Unmarshal(request(app, "GET", aliceBase+"/api/jobs", "", hdr...).Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		out := map[string]JobView{}
		for _, v := range list.Jobs {
			out[v.ID] = v
		}
		return out
	}
	enJobs, ruJobs := views(), views(ru...)
	if got := enJobs[ok].Summary; got != "Audio · MP3 320k · 1:00–end" {
		t.Errorf("English summary %q", got)
	}
	if got := ruJobs[ok].Summary; got != "Аудио · MP3 320k · 1:00–конец" {
		t.Errorf("Russian summary %q", got)
	}
	if got := enJobs[bad].Error; got != "Video unavailable. This video is private" {
		t.Errorf("English error %q", got)
	}
	if got := ruJobs[bad].Error; got != "Это видео закрыто (приватное)." {
		t.Errorf("Russian error %q", got)
	}
}
