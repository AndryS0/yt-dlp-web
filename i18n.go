package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Texts for users are written in English in the code and marked with M (a
// message with arguments) or N (a fixed text, such as a stage name, that is
// translated where it is shown). English needs no catalog. Every other
// language maps the English texts to translations in web/lang/<code>.json;
// the page and its script use the same file. A test checks that every marked
// text is translated and that no translation is left over.
//
// Placeholders: {name} inserts an argument and {name|one|other} picks the
// plural form for the number in argument name. English has two forms (one,
// other), Russian three (one, few, many).

const (
	defaultLang = "en"
	langCookie  = "ytdlpweb_lang" // set by the language switch on the page
)

type language struct {
	Code, Name string
	comma      bool // writes 1,5 instead of 1.5
}

var languages = []language{
	{Code: "en", Name: "English"},
	{Code: "ru", Name: "Русский", comma: true},
}

var catalogs = loadCatalogs()

func loadCatalogs() map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, l := range languages {
		if l.Code == defaultLang {
			continue
		}
		data, err := webFS.ReadFile("web/lang/" + l.Code + ".json")
		if err != nil {
			panic(err)
		}
		var c map[string]string
		if err := json.Unmarshal(data, &c); err != nil {
			panic(fmt.Sprintf("web/lang/%s.json: %v", l.Code, err))
		}
		out[l.Code] = c
	}
	return out
}

func langInfo(code string) (language, bool) {
	for _, l := range languages {
		if l.Code == code {
			return l, true
		}
	}
	return language{}, false
}

// requestLang picks the language for a request: the visitor's choice on the
// page, else the first supported language the browser asks for, else English.
func requestLang(r *http.Request) string {
	if c, err := r.Cookie(langCookie); err == nil {
		if _, ok := langInfo(c.Value); ok {
			return c.Value
		}
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag, _, _ := strings.Cut(part, ";")
		primary, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		if _, ok := langInfo(primary); ok {
			return primary
		}
	}
	return defaultLang
}

// Msg is a text for users. It is translated when it is shown.
type Msg struct {
	text string
	args []any // name, value pairs
	raw  bool  // yt-dlp's own words: shown as they are, apart from known errors
}

// M marks an English text for translation. args are name, value pairs for its
// placeholders; a value can be a number, a string, a Msg, a size or a span.
func M(text string, args ...any) Msg { return Msg{text: text, args: args} }

// N marks an English text that is translated later, where it is shown.
func N(text string) string { return text }

func rawMsg(text string) Msg { return Msg{text: text, raw: true} }

func (m Msg) isZero() bool { return m.text == "" }

// In renders the message in lang.
func (m Msg) In(lang string) string {
	if m.raw {
		return toolError(lang, m.text)
	}
	return tr(lang, m.text, m.args...)
}

func (m Msg) String() string { return m.In(defaultLang) }

// size and span are message arguments written the way the language writes
// file sizes and durations.
type (
	size int64
	span time.Duration
)

// tr translates an English text into lang and fills in its placeholders.
func tr(lang, text string, args ...any) string {
	if t := catalogs[lang][text]; t != "" {
		text = t
	}
	return fill(lang, text, args)
}

func fill(lang, text string, args []any) string {
	var b strings.Builder
	for {
		open := strings.IndexByte(text, '{')
		if open < 0 {
			break
		}
		end := strings.IndexByte(text[open:], '}')
		if end < 0 {
			break
		}
		end += open
		b.WriteString(text[:open])
		name, forms, plural := strings.Cut(text[open+1:end], "|")
		switch v, ok := argValue(args, name); {
		case !ok:
			b.WriteString(text[open : end+1]) // a missing argument stays visible
		case plural:
			b.WriteString(pluralForm(lang, toNumber(v), strings.Split(forms, "|")))
		default:
			b.WriteString(argText(lang, v))
		}
		text = text[end+1:]
	}
	b.WriteString(text)
	return b.String()
}

func argValue(args []any, name string) (any, bool) {
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == name {
			return args[i+1], true
		}
	}
	return nil, false
}

func argText(lang string, v any) string {
	switch x := v.(type) {
	case Msg:
		return x.In(lang)
	case size:
		return humanBytesIn(lang, int64(x))
	case span:
		return humanDurationIn(lang, time.Duration(x))
	}
	return fmt.Sprint(v)
}

func toNumber(v any) float64 {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

// pluralForm picks the form for n: English one/other, Russian one/few/many.
func pluralForm(lang string, n float64, forms []string) string {
	i := 0
	switch lang {
	case "ru":
		a := math.Abs(n)
		k := int64(a)
		switch {
		case float64(k) != a:
			i = 1 // fractions: 1,5 часа
		case k%10 == 1 && k%100 != 11:
			i = 0
		case k%10 >= 2 && k%10 <= 4 && (k%100 < 12 || k%100 > 14):
			i = 1
		default:
			i = 2
		}
	default:
		if n != 1 {
			i = 1
		}
	}
	return forms[min(i, len(forms)-1)]
}

var byteUnits = []string{N("B"), N("KB"), N("MB"), N("GB"), N("TB")}

func humanBytesIn(lang string, n int64) string {
	if n <= 0 {
		return "0 " + tr(lang, byteUnits[0])
	}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(byteUnits)-1 {
		f /= 1024
		i++
	}
	num := fmt.Sprintf("%.0f", f)
	if i > 0 && f < 10 && f != math.Trunc(f) {
		num = fmt.Sprintf("%.1f", f)
		if l, _ := langInfo(lang); l.comma {
			num = strings.Replace(num, ".", ",", 1)
		}
	}
	return num + " " + tr(lang, byteUnits[i])
}

func humanDurationIn(lang string, d time.Duration) string {
	switch {
	case d <= 0:
		return "0"
	case d%(24*time.Hour) == 0:
		return M("{n} {n|day|days}", "n", int64(d/(24*time.Hour))).In(lang)
	case d%time.Hour == 0:
		return M("{n} {n|hour|hours}", "n", int64(d/time.Hour)).In(lang)
	case d%time.Minute == 0:
		return M("{n} {n|minute|minutes}", "n", int64(d/time.Minute)).In(lang)
	}
	return d.String()
}

// toolErrors recognizes the most common complaints of yt-dlp and the sites,
// which are long and technical (Instagram's mention command-line options),
// and explains them in the visitor's language. yt-dlp's own words stay in the
// job's details. More specific patterns come first.
var toolErrors = []knownError{
	{regexp.MustCompile(`(?i)not a bot`), N("YouTube wants the server to confirm it is not a bot. Try again later."), false},
	{regexp.MustCompile(`(?i)ip address is blocked`), N("The site blocks the server's IP address. Try again later."), false},
	{regexp.MustCompile(`(?i)confirm your age|age.restricted|inappropriate for some users|not be comfortable for some audiences`), N("This video is only shown to signed-in adults."), true},
	{regexp.MustCompile(`(?i)private video|video is private|do not have permission to view|account is private`), N("This video is private."), true},
	{regexp.MustCompile(`(?i)members.only|channel's members|join this channel`), N("This video is only for the channel's members."), true},
	{regexp.MustCompile(`(?i)login required|log ?in (for access|to access|into an account)|registered users|requiring login|login page|rate.?limit|empty media response`), N("The site wants a signed-in account for this. Ask the server owner to set up cookies."), false},
	{regexp.MustCompile(`(?i)in your country|geo.?restrict`), N("This video is not available in the server's country."), true},
	{regexp.MustCompile(`(?i)premieres in|live event will begin|will begin in`), N("This video has not been released yet."), true},
	{regexp.MustCompile(`(?i)no video in this post`), N("This post has no video."), true},
	{regexp.MustCompile(`(?i)requested format is not available`), N("The chosen quality or stream is not available for this video."), false},
	{regexp.MustCompile(`(?i)http error 429|too many requests`), N("The site is limiting requests from this server. Try again later."), false},
	{regexp.MustCompile(`(?i)unsupported url: \S*tiktok\.com/\S*/photo/`), N("TikTok photo posts can't be downloaded."), true},
	{regexp.MustCompile(`(?i)unsupported url`), N("This link is not supported."), true},
	{regexp.MustCompile(`(?i)incomplete youtube id|invalid youtube id`), N("The link seems to be cut off. Copy it again."), true},
	{regexp.MustCompile(`(?i)unable to download (webpage|api page)|timed out|connection (reset|refused)|name resolution|getaddrinfo|network is unreachable`), N("The server could not reach the site. Try again later."), false},
	{regexp.MustCompile(`(?i)video unavailable|video not available|no longer available|removed by the uploader|has been removed|account .*terminated`), N("This video is unavailable."), true},
}

type knownError struct {
	re  *regexp.Regexp
	msg string
	// final: the link can't be downloaded from this server at all, so
	// trying again won't help.
	final bool
}

// knownToolError is the entry of toolErrors that explains text, or nil.
func knownToolError(text string) *knownError {
	for i := range toolErrors {
		if toolErrors[i].re.MatchString(text) {
			return &toolErrors[i]
		}
	}
	return nil
}

func toolError(lang, text string) string {
	if e := knownToolError(text); e != nil {
		return tr(lang, e.msg)
	}
	return text
}

// final reports whether m is a complaint of yt-dlp which means that the link
// can't be downloaded from this server at all.
func (m Msg) final() bool {
	e := knownToolError(m.text)
	return m.raw && e != nil && e.final
}

// userError is an error whose message is meant for users. status is the
// HTTP status of an API response.
type userError struct {
	status int
	msg    Msg
}

func (e *userError) Error() string { return e.msg.String() }

// failure is a userError for a job or request that could not be done.
func failure(m Msg) error { return &userError{http.StatusInternalServerError, m} }

func badRequest(m Msg) error { return &userError{http.StatusBadRequest, m} }

// msgOf is what users are told about err: the message of a userError, or
// the error's own text.
func msgOf(err error) Msg {
	var ue *userError
	if errors.As(err, &ue) {
		return ue.msg
	}
	return rawMsg(err.Error())
}

// orList joins names the way the language does: "YouTube, TikTok or Instagram".
func orList(lang string, names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return M("{list} or {last}", "list", strings.Join(names[:len(names)-1], ", "), "last", names[len(names)-1]).In(lang)
}
