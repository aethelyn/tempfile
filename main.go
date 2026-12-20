package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type config struct {
	Addr            string
	Dir             string // empty => auto-detect largest mountpoint at boot
	CDNURL          string // public base URL for download links, e.g. https://cdn.example.com
	APIKey          string // if non-empty, POST /upload requires this key
	TTL             time.Duration
	MaxUpload       int64
	UploadPerMin    float64
	DownloadPerMin  float64
	TrustProxy      bool
	CleanupInterval time.Duration
}

func loadConfig() (config, error) {
	cfg := config{
		Addr:            envOr("TEMPFILE_ADDR", ":8080"),
		Dir:             os.Getenv("TEMPFILE_DIR"),
		CDNURL:          strings.TrimRight(envOr("TEMPFILE_CDN_URL", os.Getenv("TEMPFILE_BASE_URL")), "/"),
		APIKey:          os.Getenv("TEMPFILE_API_KEY"),
		TTL:             time.Hour,
		MaxUpload:       25 << 20, // 25 MiB
		UploadPerMin:    10,
		DownloadPerMin:  120,
		CleanupInterval: 30 * time.Second,
	}
	var err error

	if v := os.Getenv("TEMPFILE_TTL"); v != "" {
		if cfg.TTL, err = time.ParseDuration(v); err != nil || cfg.TTL <= 0 {
			return cfg, fmt.Errorf("TEMPFILE_TTL tidak valid: %q (contoh: 1h, 30m)", v)
		}
	}
	if v := os.Getenv("TEMPFILE_MAX_UPLOAD"); v != "" {
		if cfg.MaxUpload, err = parseSize(v); err != nil || cfg.MaxUpload <= 0 {
			return cfg, fmt.Errorf("TEMPFILE_MAX_UPLOAD tidak valid: %q (contoh: 512MiB, 2GiB)", v)
		}
	}
	if v := os.Getenv("TEMPFILE_UPLOAD_PER_MIN"); v != "" {
		if cfg.UploadPerMin, err = strconv.ParseFloat(v, 64); err != nil || cfg.UploadPerMin < 0 {
			return cfg, fmt.Errorf("TEMPFILE_UPLOAD_PER_MIN tidak valid: %q", v)
		}
	}
	if v := os.Getenv("TEMPFILE_DOWNLOAD_PER_MIN"); v != "" {
		if cfg.DownloadPerMin, err = strconv.ParseFloat(v, 64); err != nil || cfg.DownloadPerMin < 0 {
			return cfg, fmt.Errorf("TEMPFILE_DOWNLOAD_PER_MIN tidak valid: %q", v)
		}
	}
	if v := os.Getenv("TEMPFILE_CLEANUP_INTERVAL"); v != "" {
		if cfg.CleanupInterval, err = time.ParseDuration(v); err != nil || cfg.CleanupInterval <= 0 {
			return cfg, fmt.Errorf("TEMPFILE_CLEANUP_INTERVAL tidak valid: %q (contoh: 30s, 5m)", v)
		}
	}
	if v := os.Getenv("TEMPFILE_TRUST_PROXY"); v != "" {
		if cfg.TrustProxy, err = strconv.ParseBool(v); err != nil {
			return cfg, fmt.Errorf("TEMPFILE_TRUST_PROXY tidak valid: %q", v)
		}
	}
	if cfg.CDNURL != "" {
		u, err := url.Parse(cfg.CDNURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return cfg, fmt.Errorf("TEMPFILE_CDN_URL tidak valid: %q (contoh: https://cdn.example.com)", cfg.CDNURL)
		}
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

var sizeSuffixes = []struct {
	suffix string
	mult   int64
}{
	{"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
	{"GB", 1_000_000_000}, {"MB", 1_000_000}, {"KB", 1_000},
	{"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1},
}

// parseSize parses values like "100", "512MiB", "10MB", "2G".
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	for _, sf := range sizeSuffixes {
		if strings.HasSuffix(s, sf.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(s, sf.suffix))
			n, err := strconv.ParseInt(num, 10, 64)
			if err != nil {
				return 0, err
			}
			return n * sf.mult, nil
		}
	}
	return strconv.ParseInt(s, 10, 64)
}

// diskSpace returns the free (available to unprivileged users) and total bytes
// of the filesystem that hosts dir.
func diskSpace(dir string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Bavail * bsize, st.Blocks * bsize, nil
}

// humanGB formats a byte count in GB (1024^3) with one decimal, e.g. "138.4 GB".
func humanGB(n uint64) string {
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 5; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func sweepLoop(ctx context.Context, store *Store, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if n := store.Sweep(now); n > 0 {
				log.Printf("cleanup: %d file kedaluwarsa dihapus", n)
			}
		}
	}
}

func main() {
	log.SetFlags(log.LstdFlags)

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("konfigurasi: %v", err)
	}

	dir := cfg.Dir
	dirSource := "TEMPFILE_DIR"
	if dir == "" {
		if d, err := detectStorageDir(); err == nil {
			dir, dirSource = d, "auto: mountpoint terbesar"
		} else {
			log.Printf("gagal mendeteksi mountpoint terbesar (%v), pakai %s", err, os.TempDir())
			dir = filepath.Join(os.TempDir(), storageSubdir)
			dirSource = "fallback: os.TempDir()"
		}
	}

	store, err := NewStore(dir, cfg.TTL)
	if err != nil {
		log.Fatalf("penyimpanan %s: %v", dir, err)
	}
	// Sweep once at boot so leftovers from an earlier run are gone immediately.
	if n := store.Sweep(time.Now()); n > 0 {
		log.Printf("cleanup saat boot: %d file kedaluwarsa dihapus", n)
	}

	app := newApp(cfg, store)
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go sweepLoop(ctx, store, cfg.CleanupInterval)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("penyimpanan : %s (%s)", dir, dirSource)
	if free, total, err := diskSpace(dir); err == nil {
		log.Printf("ruang disk  : %s bebas dari %s total di %s", humanGB(free), humanGB(total), dir)
	} else {
		log.Printf("ruang disk  : gagal membaca kapasitas %s: %v", dir, err)
	}
	log.Printf("ttl         : %s | scan cleanup tiap %s | maks upload: %s", cfg.TTL, cfg.CleanupInterval, humanBytes(cfg.MaxUpload))
	cdn := cfg.CDNURL
	if cdn == "" {
		cdn = "(otomatis dari request)"
	}
	log.Printf("cdn url     : %s", cdn)
	auth := "terbuka (tanpa API key)"
	if cfg.APIKey != "" {
		auth = "wajib API key (header X-API-Key)"
	}
	log.Printf("upload auth : %s", auth)
	log.Printf("rate limit  : upload %g/menit, download %g/menit per IP", cfg.UploadPerMin, cfg.DownloadPerMin)
	log.Printf("mendengarkan: %s", cfg.Addr)

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server: %v", err)
	}
	log.Print("server berhenti")
}
