package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// appSegment is the fixed last element of the dashboard path:
// https://host:port/<login>/<password>/yt-dlp
const appSegment = "yt-dlp"

// Logins and passwords travel in the URL path, so they are limited to
// characters that never need percent-encoding.
var credentialRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

type userConfig struct {
	Login    string `json:"login"`
	Password string `json:"password"`
}

// Config is read from a JSON file. Field names match the JSON keys.
type Config struct {
	Listen            string       `json:"listen"`
	TLSCert           string       `json:"tls_cert"`
	TLSKey            string       `json:"tls_key"`
	TrustProxyHeaders bool         `json:"trust_proxy_headers"`
	MaxConnections    int          `json:"max_connections"`
	Users             []userConfig `json:"users"`

	DownloadDir    string   `json:"download_dir"`
	TempDir        string   `json:"temp_dir"`
	RAMDir         string   `json:"ram_dir"`
	RAMMax         string   `json:"ram_max"`
	RAMMaxFile     string   `json:"ram_max_file"`
	YtDlpPath      string   `json:"yt_dlp_path"`
	FFmpegLocation string   `json:"ffmpeg_location"`
	ExtraArgs      []string `json:"extra_args"`
	AllowedHosts   []string `json:"allowed_hosts"`

	MaxConcurrentDownloads int `json:"max_concurrent_downloads"`
	MaxConcurrentProbes    int `json:"max_concurrent_probes"`
	MaxQueuedJobs          int `json:"max_queued_jobs"`
	MaxActiveJobsPerUser   int `json:"max_active_jobs_per_user"`

	MaxFileSize     string `json:"max_file_size"`
	MaxStorage      string `json:"max_storage"`
	MinFreeSpace    string `json:"min_free_space"`
	MaxDuration     string `json:"max_duration"`
	FileRetention   string `json:"file_retention"`
	DownloadTimeout string `json:"download_timeout"`
	ProbeTimeout    string `json:"probe_timeout"`

	// Values derived from the fields above by finish().
	downloadDir     string
	tempDir         string // "" = yt-dlp works inside the job folder in downloadDir
	ramDir          string // "" = RAM cache disabled
	ramMax          int64
	ramMaxFile      int64
	allowAllHosts   bool
	allowedHosts    []string
	maxFileSize     int64
	maxStorage      int64
	minFreeSpace    int64
	maxDuration     time.Duration
	retention       time.Duration
	downloadTimeout time.Duration
	probeTimeout    time.Duration
}

func defaultConfig() Config {
	return Config{
		Listen:                 ":8800",
		MaxConnections:         256,
		DownloadDir:            "downloads",
		RAMMax:                 "1G",
		YtDlpPath:              "yt-dlp",
		AllowedHosts:           []string{"youtube.com", "youtu.be", "youtube-nocookie.com", "tiktok.com", "instagram.com"},
		MaxConcurrentDownloads: 2,
		MaxConcurrentProbes:    2,
		MaxQueuedJobs:          20,
		MaxActiveJobsPerUser:   5,
		MaxFileSize:            "4G",
		MaxStorage:             "20G",
		MinFreeSpace:           "2G",
		MaxDuration:            "6h",
		FileRetention:          "24h",
		DownloadTimeout:        "4h",
		ProbeTimeout:           "90s",
	}
}

func loadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg := defaultConfig()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.finish(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

// finish validates the config and fills in the derived fields.
func (c *Config) finish() error {
	if len(c.Users) == 0 {
		return errors.New(`"users" is empty: add at least one {"login": "...", "password": "..."}`)
	}
	seen := map[string]bool{}
	for i, u := range c.Users {
		if len(u.Login) > 64 || !credentialRe.MatchString(u.Login) || strings.Trim(u.Login, ".") == "" {
			return fmt.Errorf("users[%d]: login must be 1-64 characters from A-Z a-z 0-9 . _ ~ -", i)
		}
		if len(u.Password) < 12 || len(u.Password) > 128 || !credentialRe.MatchString(u.Password) {
			return fmt.Errorf("users[%d] (%s): password must be 12-128 characters from A-Z a-z 0-9 . _ ~ - (run with -genpass to create one)", i, u.Login)
		}
		if seen[u.Login] {
			return fmt.Errorf("users[%d]: duplicate login %q", i, u.Login)
		}
		seen[u.Login] = true
	}

	c.TLSCert = os.ExpandEnv(c.TLSCert)
	c.TLSKey = os.ExpandEnv(c.TLSKey)
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New(`set both "tls_cert" and "tls_key", or neither`)
	}
	if c.Listen == "" {
		return errors.New(`"listen" is empty`)
	}
	if c.YtDlpPath == "" {
		return errors.New(`"yt_dlp_path" is empty`)
	}

	dir, err := filepath.Abs(os.ExpandEnv(c.DownloadDir))
	if err != nil || c.DownloadDir == "" {
		return errors.New(`"download_dir" is not a valid path`)
	}
	c.downloadDir = dir
	if c.tempDir, err = optionalDir(c.TempDir, "temp_dir"); err != nil {
		return err
	}
	if c.tempDir == c.downloadDir {
		c.tempDir = ""
	}
	if c.ramDir, err = optionalDir(c.RAMDir, "ram_dir"); err != nil {
		return err
	}
	if c.ramDir != "" {
		if c.ramDir == c.downloadDir || c.ramDir == c.tempDir {
			return errors.New(`"ram_dir" must be a folder of its own, not download_dir or temp_dir`)
		}
		if c.ramMax, err = parseSize(c.RAMMax); err != nil {
			return fmt.Errorf("ram_max: %w", err)
		}
		if c.ramMax < 32<<20 {
			return errors.New("ram_max must be at least 32M")
		}
		if c.ramMaxFile, err = parseSize(c.RAMMaxFile); err != nil {
			return fmt.Errorf("ram_max_file: %w", err)
		}
		if c.ramMaxFile == 0 {
			c.ramMaxFile = c.ramMax / 4
		}
		if c.ramMaxFile > c.ramMax/2 {
			return errors.New("ram_max_file can be at most half of ram_max (processing needs about twice the file size)")
		}
	}

	c.allowedHosts = nil
	for _, h := range c.AllowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		h = strings.TrimPrefix(strings.TrimPrefix(h, "*."), ".")
		switch h {
		case "":
		case "*":
			c.allowAllHosts = true
		default:
			c.allowedHosts = append(c.allowedHosts, h)
		}
	}
	if !c.allowAllHosts && len(c.allowedHosts) == 0 {
		return errors.New(`"allowed_hosts" is empty`)
	}

	for _, r := range []struct {
		name   string
		v      int
		lo, hi int
	}{
		{"max_connections", c.MaxConnections, 16, 100000},
		{"max_concurrent_downloads", c.MaxConcurrentDownloads, 1, 32},
		{"max_concurrent_probes", c.MaxConcurrentProbes, 1, 32},
		{"max_queued_jobs", c.MaxQueuedJobs, 1, 1000},
		{"max_active_jobs_per_user", c.MaxActiveJobsPerUser, 1, 1000},
	} {
		if r.v < r.lo || r.v > r.hi {
			return fmt.Errorf("%s must be between %d and %d", r.name, r.lo, r.hi)
		}
	}

	sizes := []struct {
		name string
		in   string
		out  *int64
	}{
		{"max_file_size", c.MaxFileSize, &c.maxFileSize},
		{"max_storage", c.MaxStorage, &c.maxStorage},
		{"min_free_space", c.MinFreeSpace, &c.minFreeSpace},
	}
	for _, s := range sizes {
		v, err := parseSize(s.in)
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		*s.out = v
	}

	durations := []struct {
		name string
		in   string
		out  *time.Duration
	}{
		{"max_duration", c.MaxDuration, &c.maxDuration},
		{"file_retention", c.FileRetention, &c.retention},
		{"download_timeout", c.DownloadTimeout, &c.downloadTimeout},
		{"probe_timeout", c.ProbeTimeout, &c.probeTimeout},
	}
	for _, d := range durations {
		v, err := parseDuration(d.in)
		if err != nil {
			return fmt.Errorf("%s: %w", d.name, err)
		}
		*d.out = v
	}
	if c.retention < time.Minute {
		return errors.New("file_retention must be at least 1m")
	}
	if c.probeTimeout < 5*time.Second {
		return errors.New("probe_timeout must be at least 5s")
	}
	return nil
}

func optionalDir(path, name string) (string, error) {
	path = strings.TrimSpace(os.ExpandEnv(path))
	if path == "" {
		return "", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("%q is not a valid path", name)
	}
	return abs, nil
}

func (c *Config) hostAllowed(host string) bool {
	if c.allowAllHosts {
		return true
	}
	for _, d := range c.allowedHosts {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// knownSites names the sites people know by name, for the page.
var knownSites = []struct{ domain, name string }{
	{"youtube.com", "YouTube"}, {"youtu.be", "YouTube"}, {"youtube-nocookie.com", "YouTube"},
	{"tiktok.com", "TikTok"}, {"instagram.com", "Instagram"},
}

// siteNames lists the allowed sites for the page, such as YouTube, TikTok
// and Instagram; nil when any site is allowed.
func (c *Config) siteNames() []string {
	if c.allowAllHosts {
		return nil
	}
	var names []string
	for _, h := range c.allowedHosts {
		name := h
		for _, k := range knownSites {
			if h == k.domain || strings.HasSuffix(h, "."+k.domain) {
				name = k.name
				break
			}
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}
