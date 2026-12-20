package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"hello.txt":             "hello.txt",
		"../../etc/passwd":      "passwd",
		`C:\Users\me\photo.jpg`: "photo.jpg",
		"":                      "file",
		".":                     "file",
		"..":                    "file",
		"  .hidden ":            "hidden",
		"a\x00b\nc.txt":         "abc.txt",
		"ru\xffme.txt":          "ru\ufffdme.txt",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("ä", 200) // 400 bytes
	if got := sanitizeName(long); len(got) > 180 {
		t.Errorf("sanitizeName did not truncate: %d bytes", len(got))
	}
}

func TestStoreSaveGetSweep(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e, err := st.Save(strings.NewReader("hello world"), "../rahasia/notes.txt", 1<<20, -1)
	if err != nil {
		t.Fatal(err)
	}
	if e.Name != "notes.txt" || e.Size != 11 {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if !strings.HasPrefix(filepath.Base(e.path), e.ID+".") {
		t.Fatalf("unexpected disk name: %s", e.path)
	}

	got, ok := st.Get(e.ID)
	if !ok || got.ID != e.ID {
		t.Fatalf("Get(%s) failed", e.ID)
	}
	data, err := os.ReadFile(e.path)
	if err != nil || string(data) != "hello world" {
		t.Fatalf("file content = %q, err = %v", data, err)
	}

	// Not yet expired.
	if n := st.Sweep(time.Now().Add(30 * time.Minute)); n != 0 {
		t.Fatalf("sweep removed %d files too early", n)
	}
	// Expired after > 1h: removed from disk and index.
	if n := st.Sweep(time.Now().Add(61 * time.Minute)); n != 1 {
		t.Fatalf("sweep removed %d files, want 1", n)
	}
	if _, err := os.Stat(e.path); !os.IsNotExist(err) {
		t.Fatalf("file still on disk: %v", err)
	}
	if _, ok := st.Get(e.ID); ok {
		t.Fatal("Get still returns expired entry")
	}
}

func TestStoreMaxBytes(t *testing.T) {
	st, err := NewStore(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Save(strings.NewReader("12345"), "a.txt", 4, -1); err != errTooLarge {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	des, _ := os.ReadDir(st.Dir())
	if len(des) != 0 {
		t.Fatalf("leftover files after rejected upload: %v", des)
	}
	e, err := st.Save(strings.NewReader("1234"), "a.txt", 4, -1)
	if err != nil {
		t.Fatalf("upload at exact limit failed: %v", err)
	}
	if e.Size != 4 {
		t.Fatalf("size = %d, want 4", e.Size)
	}
}

type countingReader struct {
	n int64
	r io.Reader
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestStoreAbortsEarlyWhenTooLarge(t *testing.T) {
	st, err := NewStore(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cr := &countingReader{r: strings.NewReader(strings.Repeat("x", 10<<20))}
	if _, err := st.Save(cr, "besar.bin", 1024, -1); err != errTooLarge {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	// Save must stop reading as soon as the limit is crossed (at most one
	// 64 KiB read-ahead chunk), not consume the whole body.
	if cr.n > 1024+copyChunkSize {
		t.Fatalf("read %d bytes, want <= %d (abort as soon as limit is exceeded)", cr.n, 1024+copyChunkSize)
	}
	if cr.n >= 1<<20 {
		t.Fatalf("read %d bytes: body was consumed instead of aborted", cr.n)
	}
	if des, _ := os.ReadDir(st.Dir()); len(des) != 0 {
		t.Fatalf("leftover files after aborted upload: %v", des)
	}
}

func TestStoreAppendOnlyWithKnownSize(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("abcdefgh", 1000) // 8000 bytes
	e, err := st.Save(strings.NewReader(payload), "known.bin", 1<<20, int64(len(payload)))
	if err != nil {
		t.Fatalf("save with matching size failed: %v", err)
	}
	if e.Size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", e.Size, len(payload))
	}
	if data, _ := os.ReadFile(e.path); string(data) != payload {
		t.Fatal("content mismatch after append-only save")
	}

	// Declared size larger than the limit: rejected before reading anything.
	cr := &countingReader{r: strings.NewReader(payload)}
	if _, err := st.Save(cr, "too-big.bin", 1024, 2048); err != errTooLarge {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	if cr.n != 0 {
		t.Fatalf("read %d bytes from body, want 0 (rejected up front)", cr.n)
	}

	// Declared size does not match the actual body: aborted, nothing published.
	for _, actual := range []int64{int64(len(payload)) - 1, int64(len(payload)) + 1} {
		reader := io.LimitReader(strings.NewReader(payload+payload), actual)
		if _, err := st.Save(reader, "mismatch.bin", 1<<20, int64(len(payload))); err != errSizeMismatch {
			t.Fatalf("actual %d bytes: err = %v, want errSizeMismatch", actual, err)
		}
	}
	des, _ := os.ReadDir(dir)
	if len(des) != 1 { // only known.bin
		names := make([]string, 0, len(des))
		for _, de := range des {
			names = append(names, de.Name())
		}
		t.Fatalf("unexpected files in storage dir: %v", names)
	}
}

func TestOpenAppendTempIsAppendOnly(t *testing.T) {
	dir := t.TempDir()
	f, err := openAppendTemp(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Even after seeking back to the start, writes must land at EOF (O_APPEND).
	if _, err := f.WriteString("hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(" world"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world" {
		t.Fatalf("file = %q, want append-only write at EOF", data)
	}
	if fi, _ := f.Stat(); fi.Mode().Perm() != 0o600 {
		t.Fatalf("temp file perms = %o, want 600", fi.Mode().Perm())
	}
}

func TestStoreReloadAfterRestart(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	live, err := st.Save(strings.NewReader("live"), "live.txt", 1<<20, -1)
	if err != nil {
		t.Fatal(err)
	}
	old, err := st.Save(strings.NewReader("old"), "old.txt", 1<<20, -1)
	if err != nil {
		t.Fatal(err)
	}
	// Pretend "old" was uploaded two hours ago.
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old.path, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted upload and junk in the directory.
	junkTmp := filepath.Join(dir, ".tmp-123")
	if err := os.WriteFile(junkTmp, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	st2, err := NewStore(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st2.Get(live.ID); !ok {
		t.Error("live file missing after reload")
	}
	if _, ok := st2.Get(old.ID); ok {
		t.Error("old file should not be indexed after reload")
	}
	if _, err := os.Stat(old.path); !os.IsNotExist(err) {
		t.Error("old file should be deleted after reload")
	}
	if _, err := os.Stat(junkTmp); !os.IsNotExist(err) {
		t.Error("tmp file should be deleted after reload")
	}
}

func TestStoreConcurrentSave(t *testing.T) {
	st, err := NewStore(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	const n = 20
	errs := make(chan error, n)
	ids := make(chan string, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			e, err := st.Save(strings.NewReader("data"), "same.txt", 1<<20, -1)
			if err != nil {
				errs <- err
				return
			}
			ids <- e.ID
		}(i)
	}
	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		select {
		case err := <-errs:
			t.Fatal(err)
		case id := <-ids:
			if seen[id] {
				t.Fatalf("duplicate id %s", id)
			}
			seen[id] = true
		}
	}
	files, _ := st.Stats()
	if files != n {
		t.Fatalf("Stats files = %d, want %d", files, n)
	}
}

func TestDetectStorageDir(t *testing.T) {
	dir, err := detectStorageDir()
	if err != nil {
		t.Skipf("no detectable disk mountpoint: %v", err)
	}
	f, err := os.CreateTemp(dir, ".test-*")
	if err != nil {
		t.Fatalf("detected dir %s not writable: %v", dir, err)
	}
	name := f.Name()
	_, _ = io.WriteString(f, "ok")
	_ = f.Close()
	_ = os.Remove(name)
	t.Logf("storage dir: %s", dir)
}
