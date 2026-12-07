package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

const pageCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' https: data:; " +
	"connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"

type asset struct {
	data        []byte
	contentType string
}

// App is the HTTP handler. Every request must start with
// /<login>/<password>/yt-dlp; anything else gets 403.
type App struct {
	cfg      *Config
	auth     *authenticator
	limiter  *failureLimiter
	jobs     *Manager
	prober   *Prober
	page     *template.Template
	assets   map[string]asset
	assetVer string
}

func newApp(cfg *Config, jobs *Manager, prober *Prober) *App {
	a := &App{
		cfg: cfg, auth: newAuthenticator(cfg.Users), limiter: newFailureLimiter(),
		jobs: jobs, prober: prober, assets: map[string]asset{},
	}
	h := sha256.New()
	for _, f := range []struct{ name, ctype string }{
		{"app.js", "text/javascript; charset=utf-8"},
		{"app.css", "text/css; charset=utf-8"},
	} {
		data, err := webFS.ReadFile("web/" + f.name)
		if err != nil {
			panic(err)
		}
		a.assets[f.name] = asset{data, f.ctype}
		h.Write(data)
	}
	icon := renderIcon(180)
	a.assets["icon.png"] = asset{icon, "image/png"}
	h.Write(icon)
	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		panic(err)
	}
	h.Write(page)
	a.assetVer = hex.EncodeToString(h.Sum(nil))[:12]
	a.page = template.Must(template.New("index").Parse(string(page)))
	return a
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer") // the URL contains the password
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")

	user, base, rest, ok := a.authenticate(r)
	if !ok {
		forbidden(w)
		return
	}
	a.route(w, r, user, base, rest)
}

// authenticate splits /<login>/<password>/yt-dlp[/rest] and checks the pair.
func (a *App) authenticate(r *http.Request) (user, base, rest string, ok bool) {
	p := r.URL.Path
	if len(p) < 2 || p[0] != '/' {
		return
	}
	parts := strings.SplitN(p[1:], "/", 4)
	if len(parts) < 3 || parts[2] != appSegment || parts[0] == "" || parts[1] == "" {
		return // not even shaped like a login attempt
	}
	key := clientKey(r, a.cfg.TrustProxyHeaders)
	now := time.Now()
	if a.limiter.blocked(key, now) {
		return
	}
	user, good := a.auth.check(parts[0], parts[1])
	if !good {
		if a.limiter.fail(key, now) {
			log.Printf("auth: %s blocked for %s after repeated wrong logins", key, humanDuration(a.limiter.blockFor))
		}
		return "", "", "", false
	}
	if len(parts) == 4 {
		rest = parts[3]
	}
	return user, "/" + parts[0] + "/" + parts[1] + "/" + appSegment, rest, true
}

func (a *App) route(w http.ResponseWriter, r *http.Request, user, base, rest string) {
	lang := requestLang(r)
	switch {
	case rest == "":
		if allowMethods(w, r, "GET", "HEAD") {
			a.servePage(w, user, base, lang)
		}
	case strings.HasPrefix(rest, "static/"):
		if allowMethods(w, r, "GET", "HEAD") {
			a.serveAsset(w, strings.TrimPrefix(rest, "static/"))
		}
	case rest == "api/probe":
		if allowMethods(w, r, "POST") {
			a.handleProbe(w, r, lang)
		}
	case rest == "api/jobs":
		if r.Method == http.MethodPost {
			a.handleCreateJob(w, r, user, lang)
		} else if allowMethods(w, r, "GET", "HEAD", "POST") {
			writeJSON(w, http.StatusOK, a.jobs.list(user, lang))
		}
	case strings.HasPrefix(rest, "api/jobs/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(rest, "api/jobs/"), "/")
		if !jobIDRe.MatchString(id) {
			jsonError(w, http.StatusNotFound, "not found")
			return
		}
		switch action {
		case "file":
			if allowMethods(w, r, "GET", "HEAD") {
				a.handleFile(w, r, user, id, lang)
			}
		case "log":
			if allowMethods(w, r, "GET", "HEAD") {
				lines, err := a.jobs.logLines(user, id)
				if err != nil {
					writeError(w, lang, err)
					return
				}
				writeJSON(w, http.StatusOK, map[string][]string{"lines": lines})
			}
		case "cancel", "delete":
			if !allowMethods(w, r, "POST") || !checkPost(w, r) {
				return
			}
			var err error
			if action == "cancel" {
				err = a.jobs.cancel(user, id)
			} else {
				err = a.jobs.remove(user, id)
			}
			if err != nil {
				writeError(w, lang, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			jsonError(w, http.StatusNotFound, "not found")
		}
	default:
		jsonError(w, http.StatusNotFound, "not found")
	}
}

type pageData struct {
	Base        string
	Login       string
	Version     string
	Lang        string
	Languages   []langChoice
	Catalog     map[string]string // translations for the page script
	Sites       string            // the allowed sites, e.g. "YouTube, TikTok or Instagram"
	MaxFileSize int64
	MaxDuration int64
	MaxFileText string
	Retention   string
}

// langChoice is a button of the language switch.
type langChoice struct {
	Code, Name, Short string
	Current           bool
}

// T translates a text of the page; args are name, value pairs.
func (d pageData) T(text string, args ...any) string { return tr(d.Lang, text, args...) }

func (a *App) servePage(w http.ResponseWriter, user, base, lang string) {
	data := pageData{
		Base: base, Login: user, Version: a.assetVer, Lang: lang, Catalog: catalogs[lang],
		Sites:       orList(lang, a.cfg.siteNames()),
		MaxFileSize: a.cfg.maxFileSize, MaxDuration: int64(a.cfg.maxDuration.Seconds()),
		MaxFileText: M("no limit").In(lang), Retention: humanDurationIn(lang, a.cfg.retention),
	}
	if a.cfg.maxFileSize > 0 {
		data.MaxFileText = humanBytesIn(lang, a.cfg.maxFileSize)
	}
	for _, l := range languages {
		data.Languages = append(data.Languages, langChoice{l.Code, l.Name, strings.ToUpper(l.Code), l.Code == lang})
	}
	var buf bytes.Buffer
	if err := a.page.Execute(&buf, data); err != nil {
		log.Printf("page template: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", pageCSP)
	_, _ = w.Write(buf.Bytes())
}

func (a *App) serveAsset(w http.ResponseWriter, name string) {
	as, ok := a.assets[name]
	if !ok {
		jsonError(w, http.StatusNotFound, "not found")
		return
	}
	h := w.Header()
	h.Set("Content-Type", as.contentType)
	h.Set("Cache-Control", "private, max-age=604800, immutable") // URLs carry ?v=<hash>
	_, _ = w.Write(as.data)
}

func (a *App) handleProbe(w http.ResponseWriter, r *http.Request, lang string) {
	if !checkPost(w, r) {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	u, err := normalizeURL(req.URL, a.cfg)
	if err != nil {
		writeError(w, lang, err)
		return
	}
	// Waiting for a free slot plus the probe itself may take longer than the
	// server's default write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2*a.cfg.probeTimeout + 30*time.Second))
	res, err := a.prober.probe(r.Context(), u)
	if err != nil {
		if r.Context().Err() != nil {
			return // the browser went away (e.g. a new link was pasted)
		}
		writeError(w, lang, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleCreateJob(w http.ResponseWriter, r *http.Request, user, lang string) {
	if !checkPost(w, r) {
		return
	}
	var req JobRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	spec, err := req.validate(a.cfg)
	if err != nil {
		writeError(w, lang, err)
		return
	}
	job, err := a.jobs.submit(user, spec)
	if err != nil {
		writeError(w, lang, err)
		return
	}
	log.Printf("job %s (%s): queued: %s", job.ID[:8], user, spec.summary(defaultLang))
	writeJSON(w, http.StatusCreated, map[string]string{"id": job.ID})
}

func (a *App) handleFile(w http.ResponseWriter, r *http.Request, user, id, lang string) {
	path, name, err := a.jobs.filePath(user, id)
	if err != nil {
		writeError(w, lang, err)
		return
	}
	gone := M("the file is no longer on the server").In(lang)
	f, err := os.Open(path)
	if err != nil {
		jsonError(w, http.StatusGone, gone)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		jsonError(w, http.StatusGone, gone)
		return
	}
	h := w.Header()
	h.Set("Content-Type", contentTypeFor(name))
	h.Set("Content-Disposition", contentDisposition(name))
	h.Set("Cache-Control", "private, no-store")
	// Streams from disk in small chunks (Range requests let browsers resume).
	// The write deadline is pushed forward while data keeps flowing, so a
	// slow phone can download a big file but a stalled client is dropped.
	dw := &deadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
	http.ServeContent(dw, r, name, st.ModTime(), f)
	if r.Method == http.MethodGet && dw.reachedEnd(st.Size()) {
		a.jobs.markFetched(user, id)
	}
}

type deadlineWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	next    time.Time
	status  int
	written int64
}

func (d *deadlineWriter) WriteHeader(code int) {
	d.status = code
	d.ResponseWriter.WriteHeader(code)
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	if now := time.Now(); now.After(d.next) {
		_ = d.rc.SetWriteDeadline(now.Add(2 * time.Minute))
		d.next = now.Add(15 * time.Second)
	}
	n, err := d.ResponseWriter.Write(p)
	d.written += int64(n)
	return n, err
}

// reachedEnd reports whether this response delivered the file completely,
// or its final range (the end of a resumed download).
func (d *deadlineWriter) reachedEnd(size int64) bool {
	switch d.status {
	case 0, http.StatusOK:
		return d.written == size
	case http.StatusPartialContent:
		var start, end, total int64
		if _, err := fmt.Sscanf(d.Header().Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil {
			return false
		}
		return end == size-1 && d.written == end-start+1
	}
	return false
}

func (a *App) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			a.limiter.cleanup(now)
			a.prober.cleanup()
			a.jobs.housekeep(now)
		}
	}
}

// ---- small HTTP helpers ----

func forbidden(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, "403 Forbidden\n")
}

func allowMethods(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

// checkPost refuses requests a foreign web page could forge: plain HTML
// forms cannot send application/json, and browsers mark cross-site fetches.
func checkPost(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		jsonError(w, http.StatusUnsupportedMediaType, "expected application/json")
		return false
	}
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" && s != "none" {
		jsonError(w, http.StatusForbidden, "cross-site request refused")
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeError answers with err's message for users, in lang.
func writeError(w http.ResponseWriter, lang string, err error) {
	var ue *userError
	if errors.As(err, &ue) {
		jsonError(w, ue.status, ue.msg.In(lang))
		return
	}
	jsonError(w, http.StatusInternalServerError, err.Error())
}
