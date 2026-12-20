package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// storageSubdir is the directory created inside the chosen mountpoint.
const storageSubdir = "tempfile-data"

var (
	errTooLarge     = errors.New("file too large")
	errNotFound     = errors.New("not found")
	errSizeMismatch = errors.New("file size does not match the declared size")
)

// copyChunkSize is the only payload buffer used per upload; data is streamed
// from the request straight to disk, never assembled in memory.
const copyChunkSize = 64 << 10

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, copyChunkSize)
		return &b
	},
}

// pseudoFS lists mount types that do not live on real disk space (RAM, kernel, etc).
// tmpfs is excluded on purpose so files are not kept in memory-backed storage.
var pseudoFS = map[string]bool{
	"proc": true, "sysfs": true, "devtmpfs": true, "tmpfs": true, "devpts": true,
	"cgroup": true, "cgroup2": true, "securityfs": true, "pstore": true, "bpf": true,
	"debugfs": true, "tracefs": true, "configfs": true, "fusectl": true, "mqueue": true,
	"hugetlbfs": true, "autofs": true, "binfmt_misc": true, "efivarfs": true, "ramfs": true,
	"squashfs": true, "nsfs": true, "rpc_pipefs": true, "fuse.portal": true, "fuse.gvfsd-fuse": true,
}

// Entry describes one stored file.
type Entry struct {
	ID      string
	Name    string
	Size    int64
	Expires time.Time
	path    string
}

// Store keeps uploaded files on disk and their metadata in memory.
// On disk a file is named "<id>.<original name>"; its expiry is mtime + ttl,
// so the store survives restarts and can clean up files from a previous run.
type Store struct {
	dir string
	ttl time.Duration

	mu        sync.RWMutex
	idx       map[string]*Entry
	lastSweep time.Time
}

// NewStore opens (or creates) the storage directory and indexes existing files.
func NewStore(dir string, ttl time.Duration) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, ttl: ttl, idx: make(map[string]*Entry)}
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) reload() error {
	des, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, de := range des {
		name := de.Name()
		full := filepath.Join(s.dir, name)
		if de.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".tmp-") {
			// leftover from an interrupted upload
			_ = os.Remove(full)
			continue
		}
		id, orig, ok := splitDiskName(name)
		info, err := de.Info()
		if !ok || err != nil {
			_ = os.Remove(full)
			continue
		}
		exp := info.ModTime().Add(s.ttl)
		if !exp.After(now) {
			_ = os.Remove(full)
			continue
		}
		s.idx[id] = &Entry{ID: id, Name: orig, Size: info.Size(), Expires: exp, path: full}
	}
	return nil
}

// Save streams r into the store. At most maxBytes are accepted.
//
// The payload is written append-only (O_APPEND) in fixed-size chunks to a
// hidden ".tmp-*" file and only renamed to its final name once complete, so a
// partial upload is never visible. expectedSize >= 0 means the caller already
// knows the exact byte count: the upload is rejected up front if it exceeds
// maxBytes, disk blocks for that size are reserved best-effort, and the final
// size is verified before publishing. expectedSize < 0 means unknown.
func (s *Store) Save(r io.Reader, filename string, maxBytes, expectedSize int64) (*Entry, error) {
	if expectedSize >= 0 && expectedSize > maxBytes {
		return nil, errTooLarge
	}
	name := sanitizeName(filename)

	var (
		id  string
		tmp *os.File
		err error
	)
	for attempt := 0; attempt < 5; attempt++ {
		if id, err = newID(); err != nil {
			return nil, err
		}
		s.mu.RLock()
		_, exists := s.idx[id]
		s.mu.RUnlock()
		if exists {
			continue
		}
		if _, statErr := os.Stat(filepath.Join(s.dir, id+"."+name)); errors.Is(statErr, os.ErrNotExist) {
			break
		}
		id = ""
	}
	if id == "" {
		return nil, errors.New("could not allocate a file id")
	}
	if tmp, err = openAppendTemp(s.dir); err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if expectedSize > 0 {
		// Reserve blocks without changing the file size (FALLOC_FL_KEEP_SIZE)
		// so append-only writes fill the reservation. Best effort: filesystems
		// without fallocate support simply skip the reservation.
		_ = preallocate(tmp, expectedSize)
	}

	n, err := copyStream(tmp, r, maxBytes)
	if err != nil {
		cleanup()
		return nil, err
	}
	if expectedSize >= 0 && n != expectedSize {
		cleanup()
		return nil, errSizeMismatch
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}

	full := filepath.Join(s.dir, id+"."+name)
	if err := os.Rename(tmpName, full); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}

	e := &Entry{ID: id, Name: name, Size: n, Expires: time.Now().Add(s.ttl), path: full}
	s.mu.Lock()
	s.idx[id] = e
	s.mu.Unlock()
	return e, nil
}

// Get returns the entry for id if it exists and has not expired.
func (s *Store) Get(id string) (*Entry, bool) {
	if !validID(id) {
		return nil, false
	}
	s.mu.RLock()
	e, ok := s.idx[id]
	s.mu.RUnlock()
	if !ok || !e.Expires.After(time.Now()) {
		return nil, false
	}
	return e, true
}

// Sweep deletes files older than the TTL (including orphans not in the index)
// and returns how many files were removed.
func (s *Store) Sweep(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSweep = now

	des, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, de := range des {
		if de.IsDir() {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		name := de.Name()
		expired := !info.ModTime().Add(s.ttl).After(now)
		if strings.HasPrefix(name, ".tmp-") {
			if expired {
				_ = os.Remove(filepath.Join(s.dir, name))
				removed++
			}
			continue
		}
		if !expired {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err == nil {
			removed++
		}
		if id, _, ok := splitDiskName(name); ok {
			delete(s.idx, id)
		}
	}
	// Drop index entries whose backing file disappeared.
	for id, e := range s.idx {
		if _, err := os.Stat(e.path); errors.Is(err, os.ErrNotExist) {
			delete(s.idx, id)
		}
	}
	return removed
}

// Stats returns the number of live files and their total size.
func (s *Store) Stats() (files int, bytes int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	for _, e := range s.idx {
		if e.Expires.After(now) {
			files++
			bytes += e.Size
		}
	}
	return files, bytes
}

// Dir returns the storage directory.
func (s *Store) Dir() string { return s.dir }

// LastSweep returns the time of the last completed directory scan.
func (s *Store) LastSweep() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastSweep
}

// copyStream appends src to dst in bounded chunks, stopping as soon as more
// than maxBytes would be written. dst is opened with O_APPEND, so every Write
// always lands at end-of-file and the file is never rewritten or seeked.
func copyStream(dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	bp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bp)
	buf := *bp

	var written int64
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if written+int64(nr) > maxBytes {
				return written, errTooLarge
			}
			nw, werr := dst.Write(buf[:nr])
			written += int64(nw)
			if werr != nil {
				return written, werr
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil
			}
			return written, rerr
		}
	}
}

// openAppendTemp creates a fresh hidden temp file in dir opened for append-only
// writes (O_APPEND|O_CREATE|O_EXCL, mode 0600), so data can only be appended.
func openAppendTemp(dir string) (*os.File, error) {
	for attempt := 0; attempt < 5; attempt++ {
		id, err := newID()
		if err != nil {
			return nil, err
		}
		name := filepath.Join(dir, ".tmp-"+id)
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	return nil, errors.New("could not create a temp file")
}

const idLen = 12 // base64.RawURLEncoding.EncodedLen(9)

func newID() (string, error) {
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func validID(id string) bool {
	if len(id) != idLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// splitDiskName splits "<id>.<original name>" on the first dot.
// IDs never contain a dot, so the remainder is the original name.
func splitDiskName(name string) (id, orig string, ok bool) {
	id, orig, found := strings.Cut(name, ".")
	if !found || !validID(id) || orig == "" {
		return "", "", false
	}
	return id, orig, true
}

// sanitizeName makes an uploaded filename safe to use as a path component
// while keeping it readable for the download.
func sanitizeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	// Keep well below the 255-byte filename limit, leaving room for "<id>.".
	const maxLen = 180
	if len(name) > maxLen {
		cut := 0
		for i := range name {
			if i > maxLen {
				break
			}
			cut = i
		}
		name = strings.TrimRight(name[:cut], ". ")
		if name == "" {
			return "file"
		}
	}
	return name
}

// detectStorageDir picks the writable, real-disk mountpoint with the largest
// total size and returns "<mountpoint>/tempfile-data".
func detectStorageDir() (string, error) {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", err
	}
	type candidate struct {
		point string
		total uint64
	}
	var cands []candidate
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		point := unescapeMount(f[1])
		fstype, opts := f[2], f[3]
		if pseudoFS[fstype] || hasMountOpt(opts, "ro") || seen[point] {
			continue
		}
		seen[point] = true
		var st syscall.Statfs_t
		if err := syscall.Statfs(point, &st); err != nil {
			continue
		}
		if st.Blocks == 0 || st.Bsize <= 0 {
			continue
		}
		cands = append(cands, candidate{point: point, total: st.Blocks * uint64(st.Bsize)})
	}
	if len(cands) == 0 {
		return "", errors.New("no disk mountpoint found")
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].total > cands[j].total })

	var lastErr error
	for _, c := range cands {
		dir := filepath.Join(c.point, storageSubdir)
		if err := ensureWritable(dir); err != nil {
			lastErr = err
			continue
		}
		return dir, nil
	}
	return "", lastErr
}

func ensureWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

func hasMountOpt(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}
