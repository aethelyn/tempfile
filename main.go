package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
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

const defaultAddr = ":8080"

type config struct {
	Addr               string
	Dir                string // empty => auto-detect largest mountpoint at boot
	CDNURL             string // public base URL for download links, e.g. https://cdn.example.com
	APIKey             string // if non-empty, POST /upload requires this key
	TTL                time.Duration
	MaxUpload          int64
	UploadPerMin       float64
	DownloadPerMin     float64
	TrustProxy         bool         // honour X-Forwarded-* only from peers in TrustedProxies
	TrustedProxies     []*net.IPNet // parsed TEMPFILE_TRUSTED_PROXIES + fetched URL lists
	TrustedProxiesRaw  string
	TrustedProxiesURLs []string // TEMPFILE_TRUSTED_PROXIES_URLS (e.g. CDN-published IP feeds)
	UploadDirectOnly   bool     // reject POST /upload coming via CDN/proxy
	CleanupInterval    time.Duration
}

func loadConfig() (config, error) {
	cfg := config{
		Addr:            strings.TrimSpace(os.Getenv("TEMPFILE_ADDR")),
		Dir:             os.Getenv("TEMPFILE_DIR"),
		APIKey:          os.Getenv("TEMPFILE_API_KEY"),
		TTL:             time.Hour,
		MaxUpload:       25 << 20, // 25 MiB
		UploadPerMin:    10,
		DownloadPerMin:  120,
		CleanupInterval: 30 * time.Second,
	}
	// Listen address: always :8080 unless TEMPFILE_ADDR says otherwise. Env PORT
	// from PaaS is intentionally ignored so the port stays predictable for
	// health checks (e.g. platforms that always probe port 8080).
	if cfg.Addr == "" {
		cfg.Addr = defaultAddr
	}
	if v := strings.TrimSpace(envOr("TEMPFILE_CDN_URL", os.Getenv("TEMPFILE_BASE_URL"))); v != "" {
		cdn, cdnErr := normalizeCDNURL(v)
		if cdnErr != nil {
			return cfg, fmt.Errorf("TEMPFILE_CDN_URL tidak valid: %q (%v; contoh: https://cdn.example.com)", v, cdnErr)
		}
		cfg.CDNURL = cdn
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
	if v := strings.TrimSpace(os.Getenv("TEMPFILE_TRUSTED_PROXIES")); v != "" {
		cfg.TrustedProxies, err = parseTrustedProxies(v)
		if err != nil {
			return cfg, fmt.Errorf("TEMPFILE_TRUSTED_PROXIES tidak valid: %w", err)
		}
		cfg.TrustedProxiesRaw = v
	}
	if v := strings.TrimSpace(os.Getenv("TEMPFILE_TRUSTED_PROXIES_URLS")); v != "" {
		for _, item := range strings.Split(v, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			u, uerr := url.Parse(item)
			if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return cfg, fmt.Errorf("TEMPFILE_TRUSTED_PROXIES_URLS tidak valid: %q (harus http/https URL)", item)
			}
			cfg.TrustedProxiesURLs = append(cfg.TrustedProxiesURLs, item)
		}
	}
	if v := os.Getenv("TEMPFILE_UPLOAD_DIRECT_ONLY"); v != "" {
		if cfg.UploadDirectOnly, err = strconv.ParseBool(v); err != nil {
			return cfg, fmt.Errorf("TEMPFILE_UPLOAD_DIRECT_ONLY tidak valid: %q", v)
		}
	}
	return cfg, nil
}

// parseTrustedProxies parses a comma-separated list of IPs or CIDRs that are
// allowed to supply X-Forwarded-* headers, e.g. "127.0.0.1,172.64.0.0/13,::1".
func parseTrustedProxies(raw string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			_, n, err := net.ParseCIDR(item)
			if err != nil {
				return nil, fmt.Errorf("%q bukan CIDR yang valid", item)
			}
			nets = append(nets, n)
			continue
		}
		ip := net.ParseIP(item)
		if ip == nil {
			return nil, fmt.Errorf("%q bukan IP yang valid", item)
		}
		if v4 := ip.To4(); v4 != nil {
			ip = v4
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)})
		} else {
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
		}
	}
	return nets, nil
}

// parseProxyList parses a newline/comma separated list of IPs and CIDRs (blank
// lines and # comments ignored), e.g. CacheFly's official feeds:
// https://cachefly.cachefly.net/ips/cdn.txt and .../rproxy.txt.
func parseProxyList(data []byte) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := rawLine
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parsed, err := parseTrustedProxies(line)
		if err != nil {
			return nil, fmt.Errorf("baris %q: %w", line, err)
		}
		nets = append(nets, parsed...)
	}
	return nets, nil
}

// fetchTrustedProxiesURLs downloads IP/CIDR lists (e.g. a CDN's published edge
// ranges) and merges them. Failures are logged and skipped so a flaky feed
// never prevents the server from starting.
func fetchTrustedProxiesURLs(urls []string) []*net.IPNet {
	client := &http.Client{Timeout: 5 * time.Second}
	var all []*net.IPNet
	seen := make(map[string]bool)
	for _, u := range urls {
		resp, err := client.Get(u)
		if err != nil {
			log.Printf("trusted proxies: gagal mengambil %s: %v", u, err)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			log.Printf("trusted proxies: %s menjawab %d, dilewati", u, resp.StatusCode)
			continue
		}
		if readErr != nil {
			log.Printf("trusted proxies: gagal membaca %s: %v", u, readErr)
			continue
		}
		nets, err := parseProxyList(data)
		if err != nil {
			log.Printf("trusted proxies: isi %s tidak valid: %v", u, err)
			continue
		}
		added := 0
		for _, n := range nets {
			key := n.String()
			if !seen[key] {
				seen[key] = true
				all = append(all, n)
				added++
			}
		}
		log.Printf("trusted proxies: %s -> %d IP/CIDR (%d baru)", u, len(nets), added)
	}
	return all
}

// normalizeCDNURL accepts a full URL (https://cdn.example.com) or a bare host
// (cdn.example.com -> https://cdn.example.com) and returns it without a
// trailing slash.
func normalizeCDNURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("bukan URL yang valid")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("skema harus http atau https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("host kosong")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("tidak boleh ada query atau fragment")
	}
	return strings.TrimRight(raw, "/"), nil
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

	proxiesFromURLs := 0
	if len(cfg.TrustedProxiesURLs) > 0 {
		fetched := fetchTrustedProxiesURLs(cfg.TrustedProxiesURLs)
		proxiesFromURLs = len(fetched)
		cfg.TrustedProxies = append(cfg.TrustedProxies, fetched...)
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
	manualProxies := len(cfg.TrustedProxies) - proxiesFromURLs
	switch {
	case !cfg.TrustProxy:
		log.Printf("trust proxy : nonaktif (X-Forwarded-* diabaikan, IP diambil dari koneksi langsung)")
	case len(cfg.TrustedProxies) == 0:
		log.Printf("trust proxy : aktif TAPI daftar trusted proxies kosong -> X-Forwarded-* tetap diabaikan")
	default:
		log.Printf("trust proxy : aktif, X-Forwarded-* hanya dipercaya dari %d IP/CIDR (manual: %d, URL: %d)",
			len(cfg.TrustedProxies), manualProxies, proxiesFromURLs)
	}
	if cfg.UploadDirectOnly {
		if len(cfg.TrustedProxies) == 0 {
			log.Printf("upload mode : direct-only (daftar proxy kosong; upload via CDN ditolak hanya berdasarkan Host CDN)")
		} else {
			log.Printf("upload mode : direct-only (upload via CDN/proxy ditolak; langsung ke origin diizinkan)")
		}
	} else {
		log.Printf("upload mode : normal (upload via CDN/proxy diizinkan)")
	}
	log.Printf("rate limit  : upload %g/menit, download %g/menit per IP", cfg.UploadPerMin, cfg.DownloadPerMin)
	log.Printf("mendengarkan: %s", cfg.Addr)

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server: %v", err)
	}
	log.Print("server berhenti")
}
