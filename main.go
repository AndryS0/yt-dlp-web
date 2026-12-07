// yt-dlp-web is a small web dashboard around yt-dlp for a few trusted users.
// The dashboard lives at https://host:port/<login>/<password>/yt-dlp and
// every other URL answers 403.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const version = "1.0.0"

func main() {
	configPath := flag.String("config", "config.json", "path to the JSON config file")
	genPass := flag.Bool("genpass", false, "print a random password for the config and exit")
	flag.Parse()
	if *genPass {
		fmt.Println(randomToken(24))
		return
	}
	log.SetFlags(log.Ldate | log.Ltime)
	os.Exit(run(*configPath))
}

func run(configPath string) int {
	cfg, err := loadConfig(configPath)
	if err != nil {
		log.Printf("config: %v", err)
		return 2
	}
	ytVersion, err := ytDlpVersion(cfg)
	if err != nil {
		log.Printf("cannot run yt-dlp (%q): %v. Install it or set \"yt_dlp_path\".", cfg.YtDlpPath, err)
		return 2
	}
	log.Printf("yt-dlp-web %s, yt-dlp %s, %d user(s)", version, ytVersion, len(cfg.Users))
	if err := checkFFmpeg(cfg); err != nil {
		log.Printf("WARNING: %v: merging video+audio and converting audio will fail. Install ffmpeg or set \"ffmpeg_location\".", err)
	}
	if cfg.allowAllHosts {
		log.Printf("WARNING: allowed_hosts contains \"*\": users can make the server fetch any URL")
	}
	if !prepareStorage(cfg) {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	jobs := newManager(cfg)
	jobs.start()
	app := newApp(cfg, jobs, newProber(cfg))
	go app.housekeeping(ctx)

	srv := &http.Server{
		Handler:           app,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second, // file downloads extend it while data flows
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(quietErrorLog{}, "http: ", log.Ldate|log.Ltime),
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Printf("listen: %v", err)
		return 1
	}
	ln = newLimitListener(ln, cfg.MaxConnections)

	errc := make(chan error, 1)
	if cfg.TLSCert != "" {
		certs, err := newCertReloader(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			log.Printf("tls: %v", err)
			return 2
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.GetCertificate}
		log.Printf("listening on %s (HTTPS)", ln.Addr())
		go func() { errc <- srv.ServeTLS(ln, "", "") }()
	} else {
		log.Printf("listening on %s (plain HTTP)", ln.Addr())
		if !isLoopback(cfg.Listen) {
			log.Printf("WARNING: no TLS configured; the password in the URL is only protected if an HTTPS reverse proxy is in front")
		}
		go func() { errc <- srv.Serve(ln) }()
	}

	code := 0
	select {
	case <-ctx.Done():
		log.Printf("shutting down")
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("server: %v", err)
			code = 1
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	jobs.shutdown(15 * time.Second)
	return code
}

// prepareStorage creates the folders, clears leftovers from a previous run
// and checks that the RAM cache is usable and really in RAM.
func prepareStorage(cfg *Config) bool {
	for _, d := range []struct{ name, path string }{
		{"download_dir", cfg.downloadDir}, {"temp_dir", cfg.tempDir}, {"ram_dir", cfg.ramDir},
	} {
		if d.path == "" {
			continue
		}
		if err := os.MkdirAll(d.path, 0o750); err != nil {
			if d.name == "ram_dir" {
				log.Printf("WARNING: ram_dir: %v; the RAM cache is disabled", err)
				cfg.ramDir = ""
				continue
			}
			log.Printf("%s: %v", d.name, err)
			return false
		}
		removeStaleJobDirs(d.path)
	}
	if cfg.ramDir != "" {
		if err := checkWritable(cfg.ramDir); err != nil {
			log.Printf("WARNING: ram_dir %s is not writable (%v); the RAM cache is disabled", cfg.ramDir, err)
			cfg.ramDir = ""
		}
	}
	if cfg.ramDir != "" {
		fitRAMToMemoryLimit(cfg, cgroupMemoryLimit())
	}
	if cfg.ramDir != "" {
		log.Printf("RAM cache: up to %s in %s; finished files up to %s stay in RAM",
			humanBytes(cfg.ramMax), cfg.ramDir, humanBytes(cfg.ramMaxFile))
		if inRAM, err := isRAMBacked(cfg.ramDir); err == nil && !inRAM {
			log.Printf("WARNING: ram_dir %s is not on tmpfs, so its files still go to disk", cfg.ramDir)
		}
	}
	if cfg.tempDir != "" {
		log.Printf("partial files go to %s", cfg.tempDir)
		if inRAM, err := isRAMBacked(cfg.tempDir); err == nil && inRAM {
			log.Printf("WARNING: temp_dir %s is in RAM without a size budget; big downloads can use up memory. Put RAM in ram_dir instead.", cfg.tempDir)
		}
	}
	return true
}

// ramHeadroom is what the dashboard, yt-dlp, ffmpeg and deno need next to
// the RAM cache when the service has a memory limit.
const ramHeadroom = 512 << 20

// fitRAMToMemoryLimit lowers ram_max when the RAM cache could push the service
// over its own memory limit (systemd MemoryHigh=/MemoryMax=). Files in tmpfs
// are charged to the service, so the kernel would throttle it or kill
// downloads, and killing frees none of that memory.
func fitRAMToMemoryLimit(cfg *Config, limit int64) {
	if limit <= 0 || cfg.ramMax+ramHeadroom <= limit {
		return
	}
	room := limit - ramHeadroom
	if room < 32<<20 {
		log.Printf("WARNING: the service's memory limit (%s) leaves no room for a RAM cache; it is disabled. Raise MemoryHigh/MemoryMax by ram_max.",
			humanBytes(limit))
		cfg.ramDir = ""
		return
	}
	log.Printf("WARNING: ram_max %s does not fit the service's memory limit (%s, with %s kept for the downloads themselves); using %s. Raise MemoryHigh/MemoryMax by ram_max.",
		humanBytes(cfg.ramMax), humanBytes(limit), humanBytes(ramHeadroom), humanBytes(room))
	cfg.ramMax = room
	if explicit, _ := parseSize(cfg.RAMMaxFile); explicit == 0 {
		cfg.ramMaxFile = room / 4
	} else if cfg.ramMaxFile > room/2 {
		cfg.ramMaxFile = room / 2
	}
}

func checkWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

func isLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
