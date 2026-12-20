package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testApp(t *testing.T, modify func(*config)) *app {
	t.Helper()
	cfg := config{
		TTL:             time.Hour,
		MaxUpload:       1 << 20,
		UploadPerMin:    100,
		DownloadPerMin:  100,
		CleanupInterval: time.Minute,
	}
	if modify != nil {
		modify(&cfg)
	}
	st, err := NewStore(t.TempDir(), cfg.TTL)
	if err != nil {
		t.Fatal(err)
	}
	return newApp(cfg, st)
}

func multipartBody(t *testing.T, field, filename, content string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func TestUploadDownloadFlow(t *testing.T) {
	a := testApp(t, func(c *config) { c.CDNURL = "https://cdn.example.com" })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	body, ct := multipartBody(t, "file", "laporan akhir.txt", "isi file rahasia")
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/upload", body)
	req.Header.Set("Content-Type", ct)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, body = %s", resp.StatusCode, readAll(resp.Body))
	}
	var up uploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&up); err != nil {
		t.Fatal(err)
	}
	if up.Name != "laporan akhir.txt" || up.Size != int64(len("isi file rahasia")) {
		t.Fatalf("unexpected upload response: %+v", up)
	}
	if !strings.HasPrefix(up.URL, "https://cdn.example.com/f/"+up.ID+"/") {
		t.Fatalf("url should use CDN base: %s", up.URL)
	}
	if up.Path != "/f/"+up.ID+"/laporan%20akhir.txt" {
		t.Fatalf("unexpected path: %s", up.Path)
	}

	// Download via the local server (the CDN would proxy to it).
	resp2, err := http.Get(srv.URL + up.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d", resp2.StatusCode)
	}
	if got := readAll(resp2.Body); got != "isi file rahasia" {
		t.Fatalf("download body = %q", got)
	}
	cd := resp2.Header.Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, "laporan akhir.txt") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if resp2.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff header")
	}
}

func TestDownloadRangeAndNotFound(t *testing.T) {
	a := testApp(t, nil)
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	e, err := a.store.Save(strings.NewReader("0123456789"), "angka.txt", 1<<20, -1)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/f/"+e.ID+"/angka.txt", nil)
	req.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d", resp.StatusCode)
	}
	if got := readAll(resp.Body); got != "2345" {
		t.Fatalf("range body = %q", got)
	}

	// Path traversal / unknown id.
	for _, p := range []string{"/f/xxxxxxxxxxxx/a.txt", "/f/..%2F..%2Fetc/passwd", "/f/short"} {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound && r.StatusCode != http.StatusMovedPermanently {
			t.Errorf("GET %s = %d, want 404", p, r.StatusCode)
		}
	}
}

func TestUploadRawBodyAndErrors(t *testing.T) {
	a := testApp(t, func(c *config) { c.MaxUpload = 8 })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/upload?name=halo.txt", strings.NewReader("hai"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("raw upload status = %d, body = %s", resp.StatusCode, readAll(resp.Body))
	}
	var up uploadResponse
	_ = json.NewDecoder(resp.Body).Decode(&up)
	if up.Name != "halo.txt" || !strings.HasSuffix(up.URL, "/f/"+up.ID+"/halo.txt") {
		t.Fatalf("unexpected response: %+v", up)
	}
	if !strings.HasPrefix(up.URL, srv.URL+"/f/") {
		t.Fatalf("url should be derived from request host: %s", up.URL)
	}

	// Too large.
	r2, err := http.Post(srv.URL+"/upload?name=big.txt", "application/octet-stream", strings.NewReader("123456789"))
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	if r2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status = %d, want 413", r2.StatusCode)
	}

	// Multipart without a file field.
	body, ct := multipartBody(t, "lain", "x.txt", "abc")
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/upload", body)
	req3.Header.Set("Content-Type", ct)
	r3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Body.Close()
	if r3.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing file field status = %d, want 400", r3.StatusCode)
	}
}

func TestUploadSizeHints(t *testing.T) {
	a := testApp(t, func(c *config) { c.MaxUpload = 100 })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	postMultipart := func(target, header, headerVal string) (*http.Response, uploadResponse) {
		t.Helper()
		body, ct := multipartBody(t, "file", "a.txt", "halo") // 4 bytes
		req, _ := http.NewRequest(http.MethodPost, srv.URL+target, body)
		req.Header.Set("Content-Type", ct)
		if header != "" {
			req.Header.Set(header, headerVal)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var up uploadResponse
		if resp.StatusCode == http.StatusCreated {
			if err := json.NewDecoder(resp.Body).Decode(&up); err != nil {
				t.Fatal(err)
			}
		}
		return resp, up
	}

	// Exact size hint via query and via header: accepted.
	for _, tc := range []struct{ target, header, val string }{
		{"/upload?size=4", "", ""},
		{"/upload", "X-File-Size", "4"},
		{"/upload?size=4", "X-File-Size", "4"},
		{"/upload", "", ""}, // no hint at all: streamed without preallocation
	} {
		resp, up := postMultipart(tc.target, tc.header, tc.val)
		if resp.StatusCode != http.StatusCreated || up.Size != 4 {
			t.Errorf("%s %s=%s: status = %d, size = %d; want 201 size 4", tc.target, tc.header, tc.val, resp.StatusCode, up.Size)
		}
	}

	// Hint larger than the limit: rejected up front, before the body is read.
	if resp, _ := postMultipart("/upload", "X-File-Size", "101"); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("X-File-Size over limit: status = %d, want 413", resp.StatusCode)
	}
	if resp, _ := postMultipart("/upload?size=999999", "", ""); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("?size= over limit: status = %d, want 413", resp.StatusCode)
	}
	// Hint does not match the body: aborted with 400, nothing stored.
	for _, tc := range []struct{ target, header, val string }{
		{"/upload?size=5", "", ""},
		{"/upload", "X-File-Size", "3"},
	} {
		resp, _ := postMultipart(tc.target, tc.header, tc.val)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %s=%s: status = %d, want 400 size mismatch", tc.target, tc.header, tc.val, resp.StatusCode)
		}
	}
	// Invalid hint value.
	if resp, _ := postMultipart("/upload?size=abc", "", ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("?size=abc: status = %d, want 400", resp.StatusCode)
	}
	if resp, _ := postMultipart("/upload?size=-1", "", ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("?size=-1: status = %d, want 400", resp.StatusCode)
	}
	if files, _ := a.store.Stats(); files != 4 {
		t.Errorf("stored files = %d, want 4 (failed uploads must not leave files)", files)
	}

	// Raw body: Content-Length is used as the known size automatically.
	resp, err := http.Post(srv.URL+"/upload?name=raw.txt", "application/octet-stream", strings.NewReader("1234567890"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("raw with Content-Length: status = %d, want 201", resp.StatusCode)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// TestUploadAndDownloadDoNotBufferInRAM streams a 32 MiB file through upload
// and download and checks that the process heap does not grow by anywhere near
// that size, i.e. nothing is held whole in memory.
func TestUploadAndDownloadDoNotBufferInRAM(t *testing.T) {
	const size = 32 << 20
	a := testApp(t, func(c *config) { c.MaxUpload = 64 << 20 })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/upload?name=big.bin", io.LimitReader(zeroReader{}, size))
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var up uploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&up); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || up.Size != size {
		t.Fatalf("upload status = %d, size = %d; want 201, %d", resp.StatusCode, up.Size, size)
	}

	dresp, err := http.Get(srv.URL + up.Path)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, dresp.Body)
	dresp.Body.Close()
	if err != nil || n != size {
		t.Fatalf("download copied %d bytes, err = %v; want %d bytes", n, err, size)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	const allowed = 8 << 20
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc > allowed {
		t.Fatalf("heap in use grew by %d bytes after streaming a %d byte file (limit %d); payload looks buffered in RAM",
			after.HeapAlloc-before.HeapAlloc, size, allowed)
	}
}

func TestUploadRateLimit(t *testing.T) {
	a := testApp(t, func(c *config) { c.UploadPerMin = 2; c.DownloadPerMin = 2 })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	for i := 0; i < 2; i++ {
		r, err := http.Post(srv.URL+"/upload?name=a.txt", "text/plain", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("upload %d status = %d", i+1, r.StatusCode)
		}
	}
	r, err := http.Post(srv.URL+"/upload?name=a.txt", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd upload status = %d, want 429", r.StatusCode)
	}
	if r.Header.Get("Retry-After") == "" {
		t.Fatal("429 should include Retry-After")
	}
}

func TestIndexAndHealth(t *testing.T) {
	a := testApp(t, func(c *config) { c.CDNURL = "https://files.example.com"; c.MaxUpload = 5 << 20 })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := readAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "type=\"file\"") {
		t.Fatalf("index status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, "5.0 MiB") || strings.Contains(body, "{{") {
		t.Fatalf("index template not rendered properly")
	}

	a.store.Sweep(time.Now())
	hresp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer hresp.Body.Close()
	var health map[string]any
	if err := json.NewDecoder(hresp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if health["status"] != "ok" || health["cdn_url"] != "https://files.example.com" {
		t.Fatalf("unexpected health: %v", health)
	}
	if health["last_cleanup_scan"] == "0001-01-01T00:00:00Z" {
		t.Fatal("last_cleanup_scan not updated")
	}
	free, _ := health["disk_free_bytes"].(float64)
	totalDisk, _ := health["disk_total_bytes"].(float64)
	if free <= 0 || totalDisk < free {
		t.Fatalf("disk stats missing/invalid: free=%v total=%v", health["disk_free_bytes"], health["disk_total_bytes"])
	}
}

func TestDiskSpaceAndHumanGB(t *testing.T) {
	free, total, err := diskSpace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if free == 0 || total == 0 || free > total {
		t.Fatalf("diskSpace = free %d, total %d; want 0 < free <= total", free, total)
	}
	if got := humanGB(1 << 30); got != "1.0 GB" {
		t.Errorf("humanGB(1GiB) = %q, want \"1.0 GB\"", got)
	}
	if got := humanGB(150323855360); got != "140.0 GB" {
		t.Errorf("humanGB(140GiB) = %q, want \"140.0 GB\"", got)
	}
}

func TestUploadAPIKey(t *testing.T) {
	const key = "rahasia-123"
	a := testApp(t, func(c *config) { c.APIKey = key })
	srv := httptest.NewServer(a.routes())
	defer srv.Close()

	do := func(mod func(*http.Request)) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/upload?name=a.txt", strings.NewReader("isi"))
		req.Header.Set("Content-Type", "text/plain")
		if mod != nil {
			mod(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	cases := []struct {
		name string
		mod  func(*http.Request)
		want int
	}{
		{"tanpa key", nil, http.StatusUnauthorized},
		{"key salah", func(r *http.Request) { r.Header.Set("X-API-Key", "salah") }, http.StatusUnauthorized},
		{"bearer salah", func(r *http.Request) { r.Header.Set("Authorization", "Bearer salah") }, http.StatusUnauthorized},
		{"X-API-Key benar", func(r *http.Request) { r.Header.Set("X-API-Key", key) }, http.StatusCreated},
		{"Bearer benar", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }, http.StatusCreated},
	}
	for _, tc := range cases {
		if got := do(tc.mod).StatusCode; got != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, got, tc.want)
		}
	}

	// Query fallback: ?key=<key>, sent together with the filename.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/upload?name=a.txt&key="+key, strings.NewReader("isi"))
	req.Header.Set("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("?key= benar: status = %d, want 201", resp.StatusCode)
	}

	// Download stays public (no API key needed).
	e, err := a.store.Save(strings.NewReader("publik"), "p.txt", 1<<20, -1)
	if err != nil {
		t.Fatal(err)
	}
	dresp, err := http.Get(srv.URL + "/f/" + e.ID + "/p.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer dresp.Body.Close()
	if dresp.StatusCode != http.StatusOK || readAll(dresp.Body) != "publik" {
		t.Fatalf("download with API key configured: status = %d", dresp.StatusCode)
	}
}

func TestIndexShowsAPIKeyFieldOnlyWhenRequired(t *testing.T) {
	open := testApp(t, nil)
	srv := httptest.NewServer(open.routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body := readAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(body, "id=\"apikey\"") {
		t.Error("API key field should not be rendered when TEMPFILE_API_KEY is empty")
	}

	locked := testApp(t, func(c *config) { c.APIKey = "k" })
	srv2 := httptest.NewServer(locked.routes())
	defer srv2.Close()
	resp2, err := http.Get(srv2.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body2 := readAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(body2, "id=\"apikey\"") {
		t.Error("API key field should be rendered when TEMPFILE_API_KEY is set")
	}
	if strings.Contains(body2, "k\"><") || strings.Contains(body2, "value=\"k\"") {
		t.Error("API key value must not be leaked into the page")
	}
}

func TestDefaultConfig(t *testing.T) {
	for _, k := range []string{
		"TEMPFILE_ADDR", "TEMPFILE_DIR", "TEMPFILE_CDN_URL", "TEMPFILE_BASE_URL", "TEMPFILE_API_KEY",
		"TEMPFILE_TTL", "TEMPFILE_CLEANUP_INTERVAL", "TEMPFILE_MAX_UPLOAD",
		"TEMPFILE_UPLOAD_PER_MIN", "TEMPFILE_DOWNLOAD_PER_MIN", "TEMPFILE_TRUST_PROXY",
	} {
		t.Setenv(k, "")
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxUpload != 25<<20 {
		t.Errorf("default MaxUpload = %d, want 25 MiB (%d)", cfg.MaxUpload, 25<<20)
	}
	if cfg.TTL != time.Hour {
		t.Errorf("default TTL = %s, want 1h", cfg.TTL)
	}
	if cfg.APIKey != "" || cfg.CDNURL != "" || cfg.TrustProxy {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.Addr != ":8080" || cfg.UploadPerMin != 10 || cfg.DownloadPerMin != 120 || cfg.CleanupInterval != 30*time.Second {
		t.Errorf("unexpected defaults: %+v", cfg)
	}

	t.Setenv("TEMPFILE_API_KEY", "abc")
	t.Setenv("TEMPFILE_CDN_URL", "https://cdn.example.com/")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "abc" || cfg.CDNURL != "https://cdn.example.com" {
		t.Errorf("env not applied: %+v", cfg)
	}
	t.Setenv("TEMPFILE_CDN_URL", "bukan-url")
	if _, err := loadConfig(); err == nil {
		t.Error("invalid TEMPFILE_CDN_URL should fail")
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"1024": 1024, "10KB": 10_000, "512MiB": 512 << 20, "2g": 2 << 30, "1B": 1,
	}
	for in, want := range cases {
		got, err := parseSize(in)
		if err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseSize("abc"); err == nil {
		t.Error("parseSize(abc) should fail")
	}
}

func readAll(r io.Reader) string {
	b, _ := io.ReadAll(r)
	return string(b)
}
