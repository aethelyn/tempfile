package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// multipartOverhead is added to the body limit to cover multipart boundaries and headers.
	multipartOverhead = 1 << 20
)

type app struct {
	cfg             config
	store           *Store
	uploadLimiter   *rateLimiter
	downloadLimiter *rateLimiter
	started         time.Time
}

func newApp(cfg config, store *Store) *app {
	return &app{
		cfg:             cfg,
		store:           store,
		uploadLimiter:   newRateLimiter(cfg.UploadPerMin),
		downloadLimiter: newRateLimiter(cfg.DownloadPerMin),
		started:         time.Now(),
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload", a.handleUpload)
	mux.HandleFunc("GET /f/{id}", a.handleDownload)
	mux.HandleFunc("GET /f/{id}/{name...}", a.handleDownload)
	mux.HandleFunc("GET /healthz", a.handleHealth)
	return a.logRequests(mux)
}

// peerIP returns the IP of the host that opened the TCP connection, i.e. the
// direct sender before any X-Forwarded-For header is considered.
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.Trim(host, "[]")
	if i := strings.IndexByte(host, '%'); i >= 0 { // strip IPv6 zone
		host = host[:i]
	}
	return host
}

func (a *app) isTrustedProxyIP(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return false
	}
	for _, n := range a.cfg.TrustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// fromTrustedProxy reports whether this request arrived through a configured
// proxy/CDN edge (the TCP peer is listed in TEMPFILE_TRUSTED_PROXIES). Only
// then are X-Forwarded-* headers honoured. A direct connection to the origin
// (main URL) is always identified by its real peer IP, even if the client
// sends forged X-Forwarded-* headers.
func (a *app) fromTrustedProxy(r *http.Request) bool {
	if !a.cfg.TrustProxy || len(a.cfg.TrustedProxies) == 0 {
		return false
	}
	return a.isTrustedProxyIP(peerIP(r))
}

// clientIP returns the IP used for rate limiting and logs.
//
// Direct connections use the TCP peer IP. Requests coming through a trusted
// proxy/CDN use the right-most non-proxy hop from X-Forwarded-For, so a client
// cannot spoof its IP by sending the header straight to the origin.
func (a *app) clientIP(r *http.Request) string {
	peer := peerIP(r)
	if !a.fromTrustedProxy(r) {
		return peer
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				hops = append(hops, p)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		ip := net.ParseIP(hops[i])
		if ip == nil {
			continue // ignore garbage entries
		}
		if !a.isTrustedProxyIP(ip.String()) {
			return ip.String()
		}
	}
	// No usable X-Forwarded-For or only trusted hops: fall back to the peer.
	return peer
}

func firstForwarded(v string) string {
	first, _, _ := strings.Cut(v, ",")
	return strings.TrimSpace(first)
}

func (a *app) filePath(e *Entry) string {
	return "/f/" + e.ID + "/" + url.PathEscape(e.Name)
}

// fileURL returns the direct-download link. When TEMPFILE_CDN_URL is set the
// link points at that public base URL; otherwise it is derived from the request
// (X-Forwarded-Proto/Host only when the request came via a trusted proxy).
func (a *app) fileURL(r *http.Request, e *Entry) string {
	p := a.filePath(e)
	if a.cfg.CDNURL != "" {
		return a.cfg.CDNURL + p
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if a.fromTrustedProxy(r) {
		if proto := firstForwarded(r.Header.Get("X-Forwarded-Proto")); proto == "http" || proto == "https" {
			scheme = proto
		}
		if fh := firstForwarded(r.Header.Get("X-Forwarded-Host")); fh != "" {
			host = fh
		}
	}
	return scheme + "://" + host + p
}

// isCDNHost reports whether host (with optional port) is the hostname of
// TEMPFILE_CDN_URL.
func (a *app) isCDNHost(host string) bool {
	if a.cfg.CDNURL == "" || host == "" {
		return false
	}
	u, err := url.Parse(a.cfg.CDNURL)
	if err != nil {
		return false
	}
	h := host
	if hostOnly, _, err := net.SplitHostPort(host); err == nil {
		h = hostOnly
	}
	h = strings.Trim(h, "[]")
	return strings.EqualFold(h, u.Hostname())
}

// uploadBlockedByProxy reports whether an upload must be rejected because it
// arrived through a CDN/proxy instead of directly at the origin. It checks:
//  1. the TCP peer is in the trusted-proxy/CDN list;
//  2. the request Host is the CDN hostname;
//  3. (when the peer is a trusted proxy) X-Forwarded-Host is the CDN hostname.
func (a *app) uploadBlockedByProxy(r *http.Request) bool {
	if !a.cfg.UploadDirectOnly {
		return false
	}
	if len(a.cfg.TrustedProxies) > 0 && a.isTrustedProxyIP(peerIP(r)) {
		return true
	}
	if a.isCDNHost(r.Host) {
		return true
	}
	if a.fromTrustedProxy(r) && a.isCDNHost(firstForwarded(r.Header.Get("X-Forwarded-Host"))) {
		return true
	}
	return false
}

type uploadResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	URL       string    `json:"url"`
	Path      string    `json:"path"`
	ExpiresAt time.Time `json:"expires_at"`
	ExpiresIn int64     `json:"expires_in_seconds"`
}

// uploadKey extracts the API key from X-API-Key, Authorization: Bearer, or ?key=.
func uploadKey(r *http.Request) string {
	if k := r.Header.Get("X-API-Key"); k != "" {
		return k
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		if scheme, token, ok := strings.Cut(auth, " "); ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(token)
		}
	}
	return r.URL.Query().Get("key")
}

// uploadAuthorized reports whether the request may upload. Upload is open when
// no API key is configured; otherwise the key must match in constant time.
func (a *app) uploadAuthorized(r *http.Request) bool {
	if a.cfg.APIKey == "" {
		return true
	}
	got := uploadKey(r)
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.APIKey)) == 1
}

func (a *app) handleUpload(w http.ResponseWriter, r *http.Request) {
	if !a.uploadLimiter.Allow(a.clientIP(r)) {
		w.Header().Set("Retry-After", "10")
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("terlalu banyak upload dari IP ini (maks %g/menit), coba lagi sebentar", a.cfg.UploadPerMin))
		return
	}
	if a.uploadBlockedByProxy(r) {
		writeError(w, http.StatusForbidden, "upload hanya diterima langsung dari origin, bukan via CDN/proxy")
		return
	}
	if !a.uploadAuthorized(r) {
		if uploadKey(r) == "" {
			writeError(w, http.StatusUnauthorized, "API key wajib untuk upload (kirim header X-API-Key atau Authorization: Bearer)")
		} else {
			writeError(w, http.StatusUnauthorized, "API key salah")
		}
		return
	}

	// Cap the whole request body; Save also stops reading after MaxUpload+1
	// bytes and aborts the upload as soon as the limit is crossed.
	r.Body = http.MaxBytesReader(w, r.Body, a.cfg.MaxUpload+multipartOverhead)

	var (
		entry *Entry
		err   error
	)
	if ct := r.Header.Get("Content-Type"); strings.HasPrefix(ct, "multipart/form-data") {
		entry, err = a.saveMultipart(r)
	} else {
		// Raw body upload: POST /upload?name=foo.txt (or X-Filename header).
		name := r.URL.Query().Get("name")
		if name == "" {
			name = r.Header.Get("X-Filename")
		}
		if name == "" {
			name = "file"
		}
		// For raw uploads the HTTP Content-Length is the exact file size
		// (-1 for chunked/unknown), so the store can reserve blocks up front.
		entry, err = a.store.Save(r.Body, name, a.cfg.MaxUpload, r.ContentLength)
	}
	if err != nil {
		a.writeUploadError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, uploadResponse{
		ID:        entry.ID,
		Name:      entry.Name,
		Size:      entry.Size,
		URL:       a.fileURL(r, entry),
		Path:      a.filePath(entry),
		ExpiresAt: entry.Expires.UTC(),
		ExpiresIn: int64(time.Until(entry.Expires).Seconds()),
	})
}

func (a *app) saveMultipart(r *http.Request) (*Entry, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: tidak ada file di field 'file'", errBadRequest)
		}
		if err != nil {
			return nil, err
		}
		if part.FormName() == "file" && part.FileName() != "" {
			expected, sizeErr := declaredSize(r, part)
			if sizeErr != nil {
				_ = part.Close()
				return nil, sizeErr
			}
			entry, saveErr := a.store.Save(part, part.FileName(), a.cfg.MaxUpload, expected)
			_ = part.Close()
			return entry, saveErr
		}
		_ = part.Close()
	}
}

// declaredSize returns the optional size hint for a multipart upload, taken
// from the X-File-Size header, ?size=, or the part's own Content-Length header.
// -1 means the size is unknown and the upload streams without preallocation.
func declaredSize(r *http.Request, part *multipart.Part) (int64, error) {
	raw := r.Header.Get("X-File-Size")
	if raw == "" {
		raw = r.URL.Query().Get("size")
	}
	if raw == "" {
		raw = part.Header.Get("Content-Length")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return -1, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: ukuran file tidak valid: %q", errBadRequest, raw)
	}
	return n, nil
}

type badRequestError struct{ msg string }

func (e badRequestError) Error() string { return e.msg }

var errBadRequest error = badRequestError{msg: "permintaan tidak valid"}

func (a *app) writeUploadError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	switch {
	case errors.Is(err, errTooLarge), errors.As(err, &maxErr):
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file terlalu besar (maks %s)", humanBytes(a.cfg.MaxUpload)))
	case errors.Is(err, errSizeMismatch):
		writeError(w, http.StatusBadRequest, "ukuran file tidak sesuai dengan yang dideklarasikan")
	case errors.Is(err, errBadRequest):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, io.ErrUnexpectedEOF):
		writeError(w, http.StatusBadRequest, "upload terputus")
	default:
		log.Printf("upload error: %v", err)
		writeError(w, http.StatusInternalServerError, "gagal menyimpan file")
	}
}

func (a *app) handleDownload(w http.ResponseWriter, r *http.Request) {
	if !a.downloadLimiter.Allow(a.clientIP(r)) {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("terlalu banyak download dari IP ini (maks %g/menit), coba lagi sebentar", a.cfg.DownloadPerMin))
		return
	}

	entry, ok := a.store.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "file tidak ditemukan atau sudah kedaluwarsa")
		return
	}
	f, err := os.Open(entry.path)
	if err != nil {
		writeError(w, http.StatusNotFound, "file tidak ditemukan atau sudah kedaluwarsa")
		return
	}
	defer f.Close()

	buf := make([]byte, 512)
	n, _ := io.ReadFull(f, buf)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, "gagal membaca file")
		return
	}

	h := w.Header()
	h.Set("Content-Type", http.DetectContentType(buf[:n]))
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": entry.Name})
	if disp == "" {
		disp = "attachment"
	}
	h.Set("Content-Disposition", disp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	http.ServeContent(w, r, entry.Name, time.Time{}, f)
}

func (a *app) handleHealth(w http.ResponseWriter, r *http.Request) {
	files, total := a.store.Stats()
	resp := map[string]any{
		"status":            "ok",
		"files":             files,
		"bytes":             total,
		"dir":               a.store.Dir(),
		"ttl":               a.cfg.TTL.String(),
		"cleanup_interval":  a.cfg.CleanupInterval.String(),
		"last_cleanup_scan": a.store.LastSweep().UTC(),
		"cdn_url":           a.cfg.CDNURL,
		"max_upload":        a.cfg.MaxUpload,
		"uptime":            time.Since(a.started).Round(time.Second).String(),
	}
	if free, total, err := diskSpace(a.store.Dir()); err == nil {
		resp["disk_free_bytes"] = free
		resp["disk_total_bytes"] = total
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

func (a *app) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/healthz" {
			return
		}
		log.Printf("%s %s %d %s %s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond), a.clientIP(r))
	})
}
