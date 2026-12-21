package daemon

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Source upload limits and layout constants.
const (
	// defaultMaxUploadBytes bounds one source bundle; override with
	// SMALLCLOUD_MAX_UPLOAD_BYTES (parsed in cli, injected via NewSourceStore
	// callers).
	defaultMaxUploadBytes = 512 << 20
	// sourceKeepGenerations bounds how many promoted trees are retained per
	// app beyond the live one.
	sourceKeepGenerations = 3
	// maxTarEntries bounds decompression-bomb iteration.
	maxTarEntries = 200_000
)

var (
	ErrSourceInvalid  = errors.New("invalid source bundle")
	ErrSourceTooLarge = errors.New("source bundle exceeds maximum size")
	ErrSourceNotFound = errors.New("source ref not found")
	ErrDomainConflict = errors.New("domain already claimed")
	// ErrSourceUploadBudget rejects a chunk commit once the store-wide
	// staged-upload ledger exceeds the global disk budget — the per-app
	// session cap alone leaves total staged bytes unbounded across apps.
	ErrSourceUploadBudget = errors.New("global staged-upload budget exceeded")
	// ErrSourceNamespaceLimit rejects new app build roots once the
	// store-wide app count is exhausted — promoted trees are GC'd per
	// app but the app count itself was unbounded.
	ErrSourceNamespaceLimit = errors.New("source namespace limit reached")
)

// SourceStore manages staged tar uploads and the content-addressed builds
// tree at <root>/<org>/<app>/<sha256>.
type SourceStore struct {
	root     string
	maxBytes int64
	// sessionsMu serializes chunk-session admission (count + create) so
	// concurrent first PUTs can't race past maxChunkSessions.
	sessionsMu sync.Mutex
	// chunkBytesMu guards the global staged-upload ledger. The per-app
	// session cap bounds one app, not total disk — chunk sessions across
	// app names share one byte budget.
	chunkBytesMu sync.Mutex
	chunkBytes   map[string]int64
	chunkTotal   int64
	chunkBudget  int64
	// nsMu serializes the namespace check-and-create in StageUpload so
	// concurrent first uploads can't race past maxSourceNamespaces.
	nsMu sync.Mutex
	// putMu serializes chunk file write+rename — concurrent PUTs at the
	// same index share one .tmp path and would interleave bytes.
	putMu sync.Mutex
}

// NewSourceStore returns a store rooted at <root>; maxBytes<=0 uses the
// default cap.
func NewSourceStore(root string, maxBytes int64) *SourceStore {
	if maxBytes <= 0 {
		maxBytes = defaultMaxUploadBytes
	}
	// Global staged-upload budget: allows several max-size concurrent
	// uploads while capping total chunk bytes at 4GiB across all apps.
	// The floor keeps two max-size sessions possible even when
	// SMALLCLOUD_MAX_UPLOAD_BYTES is raised above 2GiB.
	budget := int64(4) << 30
	if 2*maxBytes > budget {
		budget = 2 * maxBytes
	}
	s := &SourceStore{root: root, maxBytes: maxBytes,
		chunkBytes: make(map[string]int64), chunkBudget: budget}
	s.rebuildChunkLedger()
	return s
}

// rebuildChunkLedger re-accounts staged chunk bytes after a restart —
// the in-memory ledger starts empty while .chunks/ dirs persist on disk,
// which would let orphaned sessions bypass the global budget until the
// next per-app sweep.
func (s *SourceStore) rebuildChunkLedger() {
	base := filepath.Join(s.root, ".chunks")
	_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, "chunk-") && !strings.HasPrefix(name, ".chunk-") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			dir := filepath.Dir(path)
			s.chunkBytes[dir] += info.Size()
			s.chunkTotal += info.Size()
		}
		return nil
	})
}

// SourceRef returns the canonical ref form for a hex digest.
func SourceRef(sha256Hex string) string {
	return "sha256:" + strings.ToLower(strings.TrimSpace(sha256Hex))
}

// ValidateSourceRef enforces the sha256:<64-hex> ref shape.
func ValidateSourceRef(ref string) (digest string, err error) {
	ref = strings.TrimSpace(ref)
	rest, ok := strings.CutPrefix(ref, "sha256:")
	if !ok {
		return "", fmt.Errorf("%w: expected sha256:<hex>, got %q", ErrSourceInvalid, ref)
	}
	if len(rest) != sha256.Size*2 {
		return "", fmt.Errorf("%w: malformed digest %q", ErrSourceInvalid, rest)
	}
	if _, err := hex.DecodeString(rest); err != nil {
		return "", fmt.Errorf("%w: malformed digest %q", ErrSourceInvalid, rest)
	}
	return strings.ToLower(rest), nil
}

// StageUpload streams a tar bundle into a staging dir, validating every
// entry, then atomically promotes it to the content-addressed builds tree.
// expectSHA (hex) is checked against the streamed bytes when non-empty.
// A partial or failed upload is never promoted.
func (s *SourceStore) StageUpload(orgID, appName, expectSHA string, r io.Reader) (ref, buildDir string, err error) {
	return s.stageUpload(orgID, appName, expectSHA, r, false)
}

// StageGitHubUpload is StageUpload for archives fetched from a git host's
// codeload endpoint, which wraps the tree in a single "<repo>-<ref>/"
// root directory — the wrapper is stripped before promotion.
func (s *SourceStore) StageGitHubUpload(orgID, appName, expectSHA string, r io.Reader) (ref, buildDir string, err error) {
	return s.stageUpload(orgID, appName, expectSHA, r, true)
}

func (s *SourceStore) stageUpload(orgID, appName, expectSHA string, r io.Reader, unwrapRoot bool) (ref, buildDir string, err error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return "", "", err
	}
	appRoot := filepath.Join(s.root, orgID, appName)
	s.nsMu.Lock()
	if _, err := os.Stat(appRoot); err != nil {
		// New namespace — enforce the store-wide app cap before creating
		// it. Existing apps always pass (updates/deploys to known apps).
		if n := s.namespaceCount(); n >= maxSourceNamespaces {
			s.nsMu.Unlock()
			return "", "", ErrSourceNamespaceLimit
		}
	}
	err = os.MkdirAll(appRoot, 0o755)
	s.nsMu.Unlock()
	if err != nil {
		return "", "", fmt.Errorf("create app build root: %w", err)
	}
	// A failed upload must not leave an empty appRoot behind —
	// namespaceCount would charge it against the cap forever. os.Remove
	// only succeeds on an empty dir, so pre-existing trees are safe.
	// Registered before the stageDir defer so it runs after staging is
	// cleaned up (defers run LIFO).
	defer func() {
		if err != nil {
			_ = os.Remove(appRoot)
		}
	}()
	stageDir, err := os.MkdirTemp(appRoot, ".staging-*")
	if err != nil {
		return "", "", fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	h := sha256.New()
	total, err := s.extractTar(io.TeeReader(io.LimitReader(r, s.maxBytes+1), h), stageDir)
	if err != nil {
		return "", "", err
	}
	if total > s.maxBytes {
		return "", "", ErrSourceTooLarge
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if expectSHA != "" && !strings.EqualFold(expectSHA, gotSHA) {
		return "", "", fmt.Errorf("%w: sha256 mismatch (declared %s, got %s)", ErrSourceInvalid, expectSHA, gotSHA)
	}

	// Codeload archives wrap the tree in a single "<repo>-<ref>/" root —
	// unwrap so build detection sees repo files. Only applied on the
	// gitops path: a user tarball whose repo is one top-level dir must
	// keep its layout.
	promoteDir := stageDir
	if unwrapRoot {
		if ents, rerr := os.ReadDir(stageDir); rerr == nil && len(ents) == 1 && ents[0].IsDir() {
			promoteDir = filepath.Join(stageDir, ents[0].Name())
		}
	}

	buildDir = filepath.Join(appRoot, gotSHA)
	if _, err := os.Stat(buildDir); err == nil {
		return SourceRef(gotSHA), buildDir, nil // dedup: tree already promoted
	}
	if err := os.Rename(promoteDir, buildDir); err != nil {
		return "", "", fmt.Errorf("promote source tree: %w", err)
	}
	return SourceRef(gotSHA), buildDir, nil
}

// extractTar validates and writes each entry under stageDir. Returns bytes
// consumed from the (limited) stream — exceeding maxBytes surfaces as
// ErrSourceTooLarge via a non-EOF-terminated read.
func (s *SourceStore) extractTar(r io.Reader, stageDir string) (int64, error) {
	tr := tar.NewReader(r)
	var n int64
	var entries int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				return n, ErrSourceTooLarge
			}
			return n, fmt.Errorf("%w: read tar: %v", ErrSourceInvalid, err)
		}
		// PAX global headers ('g') precede real entries in tarballs
		// produced by git/codeload — metadata, not files. Per-file 'x'
		// headers are already merged into the following entry by
		// archive/tar and never surface here.
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if entries++; entries > maxTarEntries {
			return n, ErrSourceTooLarge
		}
		n += hdr.Size // advisory; the LimitReader on the raw stream enforces the real cap
		cleanName, err := validateSourceTarEntry(hdr)
		if err != nil {
			return n, err
		}
		dest := filepath.Join(stageDir, filepath.FromSlash(cleanName))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return n, fmt.Errorf("mkdir %q: %w", cleanName, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			if err := writeSourceEntry(stageDir, dest, tr, hdr.Size, mode); err != nil {
				return n, err
			}
		default:
			return n, fmt.Errorf("%w: unsupported entry type %q for %q (links/devices/fifos rejected)", ErrSourceInvalid, hdr.Typeflag, hdr.Name)
		}
	}
}

// validateSourceTarEntry is validateTarEntry extended for source trees:
// directories pass; every other non-regular type is rejected so symlinks and
// hardlinks can never redirect writes outside the staging dir.
func validateSourceTarEntry(hdr *tar.Header) (string, error) {
	if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA && hdr.Typeflag != tar.TypeDir {
		return "", fmt.Errorf("%w: unsupported entry type %q for %q", ErrSourceInvalid, hdr.Typeflag, hdr.Name)
	}
	if hdr.Size < 0 {
		return "", fmt.Errorf("%w: invalid negative size %d for %q", ErrSourceInvalid, hdr.Size, hdr.Name)
	}
	if strings.HasPrefix(hdr.Name, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrSourceInvalid, hdr.Name)
	}
	// Backslash is a separator on Windows — a name like "..\evil" passes
	// the forward-slash checks above but escapes the staging dir there.
	if strings.ContainsRune(hdr.Name, '\\') {
		return "", fmt.Errorf("%w: backslash in path %q", ErrSourceInvalid, hdr.Name)
	}
	cleanName := path.Clean(hdr.Name)
	if cleanName == "." || strings.HasPrefix(cleanName, "/") || strings.HasPrefix(cleanName, "..") || strings.Contains(cleanName, "/../") || strings.HasSuffix(cleanName, "/..") {
		return "", fmt.Errorf("%w: path %q escapes the bundle", ErrSourceInvalid, hdr.Name)
	}
	return cleanName, nil
}

// writeSourceEntry writes one regular tar member through the atomic temp+rename
// pattern with the member's mode preserved (build contexts need exec bits).
func writeSourceEntry(stageDir, dest string, r io.Reader, size int64, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("mkdir for %q: %w", dest, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".tmp-src-*")
	if err != nil {
		return fmt.Errorf("create temp for %q: %w", dest, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpName)
	}
	written, err := io.Copy(tmp, io.LimitReader(r, size+1))
	if err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write %q: %w", dest, err)
	}
	if written != size {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("%w: truncated entry for %q (declared %d, got %d)", ErrSourceInvalid, dest, size, written)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod %q: %w", dest, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close %q: %w", dest, err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		cleanup()
		return fmt.Errorf("rename %q: %w", dest, err)
	}
	return nil
}

// DeleteAppData removes every stored byte for an app: promoted source
// trees and in-flight chunk sessions. Called on app deletion so
// delete-and-reupload cannot launder disk past GC.
func (s *SourceStore) DeleteAppData(orgID, appName string) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return
	}
	_ = os.RemoveAll(filepath.Join(s.root, orgID, appName))
	chunkRoot := filepath.Join(s.root, ".chunks", orgID, appName)
	_ = os.RemoveAll(chunkRoot)
	s.forgetChunkPrefix(chunkRoot)
}

// namespaceCount returns the number of org/app build roots — two-level
// scan, dot-prefixed entries (.chunks, .staging-*) excluded. Uploads are
// infrequent enough that the scan cost is irrelevant.
func (s *SourceStore) namespaceCount() int {
	orgs, err := os.ReadDir(s.root)
	if err != nil {
		return 0
	}
	total := 0
	for _, org := range orgs {
		if !org.IsDir() || strings.HasPrefix(org.Name(), ".") {
			continue
		}
		apps, err := os.ReadDir(filepath.Join(s.root, org.Name()))
		if err != nil {
			continue
		}
		for _, app := range apps {
			if app.IsDir() && !strings.HasPrefix(app.Name(), ".") {
				total++
			}
		}
	}
	return total
}

// Resolve maps a source ref to a promoted build dir.
func (s *SourceStore) Resolve(orgID, appName, ref string) (string, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return "", err
	}
	digest, err := ValidateSourceRef(ref)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(s.root, orgID, appName, digest)
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("%w: %s for %s/%s", ErrSourceNotFound, ref, orgID, appName)
	}
	return dir, nil
}

// GC removes promoted trees beyond the retention window, keeping the
// sourceKeepGenerations newest plus every keepRefs digest (the live tree
// and the standby release's tree — a rollback restart rebuilds from it).
func (s *SourceStore) GC(orgID, appName string, keepRefs ...string) error {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return err
	}
	appRoot := filepath.Join(s.root, orgID, appName)
	ents, err := os.ReadDir(appRoot)
	if err != nil {
		return nil // nothing to clean
	}
	type cand struct {
		name string
		mt   time.Time
	}
	var trees []cand
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".staging-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		trees = append(trees, cand{e.Name(), info.ModTime()})
	}
	if len(trees) <= sourceKeepGenerations+1 {
		return nil
	}
	sort.Slice(trees, func(i, j int) bool { return trees[i].mt.After(trees[j].mt) })
	keepDigests := make(map[string]bool, len(keepRefs))
	for _, ref := range keepRefs {
		if d, err := ValidateSourceRef(ref); err == nil {
			keepDigests[d] = true
		}
	}
	kept := 0
	for _, t := range trees {
		if keepDigests[t.name] || kept < sourceKeepGenerations {
			kept++
			continue
		}
		_ = os.RemoveAll(filepath.Join(appRoot, t.name))
	}
	return nil
}

// --- Chunked uploads -----------------------------------------------------
// Relayed clients (the CP task body caps near 1MiB) stage large bundles as
// sequential chunks under builds/.chunks, then complete promotes the
// concatenation through the same StageUpload validation path.

const (
	maxChunkBytes  = 1 << 20
	maxUploadIDLen = 128
	// chunkSessionTTL bounds abandoned upload sessions; sessions idle
	// longer are swept on the next PutChunk for the same app.
	chunkSessionTTL = time.Hour
	// maxChunkSessions bounds concurrent in-flight uploads per app —
	// each can hold up to maxBytes, so unbounded sessions are a disk
	// exhaustion vector for org-scoped tokens.
	maxChunkSessions = 8
	// maxSourceNamespaces bounds total org/app build roots — promoted
	// trees are retained per app (sourceKeepGenerations × maxBytes), so
	// an unbounded app count is a disk exhaustion vector even though
	// each app's footprint is capped.
	maxSourceNamespaces = 1024
)

func validUploadID(id string) bool {
	if len(id) < 8 || len(id) > maxUploadIDLen {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *SourceStore) chunkDir(orgID, appName, uploadID string) (string, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return "", err
	}
	if !validUploadID(uploadID) {
		return "", fmt.Errorf("%w: bad upload id %q", ErrSourceInvalid, uploadID)
	}
	return filepath.Join(s.root, ".chunks", orgID, appName, uploadID), nil
}

// accountChunkBytes applies a signed delta to a session's staged-byte
// ledger entry — chunk rewrites at the same index adjust rather than
// double-count.
func (s *SourceStore) accountChunkBytes(dir string, delta int64) {
	s.chunkBytesMu.Lock()
	defer s.chunkBytesMu.Unlock()
	s.chunkBytes[dir] += delta
	s.chunkTotal += delta
}

// forgetChunkDir releases a session's staged-byte accounting.
func (s *SourceStore) forgetChunkDir(dir string) {
	s.chunkBytesMu.Lock()
	defer s.chunkBytesMu.Unlock()
	if n, ok := s.chunkBytes[dir]; ok {
		s.chunkTotal -= n
		delete(s.chunkBytes, dir)
	}
}

// forgetChunkPrefix releases accounting for every session under a dir —
// app deletion removes the whole .chunks/<org>/<app> subtree. The
// trailing separator keeps "app" from matching "app2".
func (s *SourceStore) forgetChunkPrefix(prefix string) {
	s.chunkBytesMu.Lock()
	defer s.chunkBytesMu.Unlock()
	for dir, n := range s.chunkBytes {
		if strings.HasPrefix(dir, prefix+string(filepath.Separator)) {
			s.chunkTotal -= n
			delete(s.chunkBytes, dir)
		}
	}
}

// PutChunk stores one chunk of an in-flight upload. index must fit the
// bundle cap; the running total is enforced against maxBytes.
func (s *SourceStore) PutChunk(orgID, appName, uploadID string, index int, r io.Reader) error {
	dir, err := s.chunkDir(orgID, appName, uploadID)
	if err != nil {
		return err
	}
	// The index bound assumes chunks of at least 64KiB — clients may send
	// up to maxChunkBytes each, but smaller chunks are legal, so sizing
	// the space by maxChunkBytes would reject valid maxBytes bundles
	// (the CP relay sends 512KiB chunks).
	maxIndex := int64(s.maxBytes/(64<<10)) + 1
	if int64(index) < 0 || int64(index) > maxIndex {
		return fmt.Errorf("%w: chunk index %d out of range", ErrSourceInvalid, index)
	}
	// Admission (sweep + create) must be atomic: concurrent first PUTs
	// for different upload IDs would otherwise all observe <cap active
	// sessions and all create dirs, bypassing maxChunkSessions.
	s.sessionsMu.Lock()
	if err := s.sweepChunkSessions(orgID, appName, dir); err != nil {
		s.sessionsMu.Unlock()
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.sessionsMu.Unlock()
		return fmt.Errorf("create chunk dir: %w", err)
	}
	s.sessionsMu.Unlock()
	// Serialize the tmp-write → rename → ledger sequence per store: two
	// concurrent PUTs at the same index share .chunk-%08d.tmp and would
	// interleave bytes, desyncing the ledger from disk.
	s.putMu.Lock()
	defer s.putMu.Unlock()
	tmp := filepath.Join(dir, fmt.Sprintf(".chunk-%08d.tmp", index))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create chunk: %w", err)
	}
	n, copyErr := io.Copy(f, io.LimitReader(r, maxChunkBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(tmp)
		return fmt.Errorf("write chunk: %w", copyErr)
	}
	if closeErr != nil {
		os.Remove(tmp)
		return fmt.Errorf("write chunk: %w", closeErr)
	}
	if n > maxChunkBytes {
		os.Remove(tmp)
		return fmt.Errorf("%w: chunk exceeds %d bytes", ErrSourceInvalid, maxChunkBytes)
	}
	dest := filepath.Join(dir, fmt.Sprintf("chunk-%08d", index))
	var prev int64
	if info, err := os.Stat(dest); err == nil {
		prev = info.Size()
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("commit chunk: %w", err)
	}
	s.accountChunkBytes(dir, n-prev)
	if s.chunkBudgetExceeded() {
		// Global staged-upload budget exceeded — drop this session;
		// the client retries once other uploads drain.
		os.RemoveAll(dir)
		s.forgetChunkDir(dir)
		return ErrSourceUploadBudget
	}
	return s.checkChunkTotal(dir)
}

// chunkBudgetExceeded reports whether staged bytes exceed the global cap.
func (s *SourceStore) chunkBudgetExceeded() bool {
	s.chunkBytesMu.Lock()
	defer s.chunkBytesMu.Unlock()
	return s.chunkTotal > s.chunkBudget
}

// sweepChunkSessions drops session dirs idle past chunkSessionTTL and
// refuses new sessions once maxChunkSessions are live for the app.
func (s *SourceStore) sweepChunkSessions(orgID, appName, currentDir string) error {
	parent := filepath.Dir(currentDir)
	ents, err := os.ReadDir(parent)
	if err != nil {
		return nil // no sessions yet
	}
	cutoff := time.Now().Add(-chunkSessionTTL)
	active := 0
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(parent, e.Name())
		if info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(full)
			s.forgetChunkDir(full)
			continue
		}
		if full != currentDir {
			active++
		}
	}
	if active >= maxChunkSessions {
		if _, err := os.Stat(currentDir); err != nil {
			return errors.New("too many concurrent chunked uploads for app")
		}
	}
	return nil
}

// chunkReader streams chunk files in order, opening each only when the
// previous hits EOF — opening every chunk up front exhausts the process
// fd limit on large bundles.
type chunkReader struct {
	dir   string
	names []string
	idx   int
	cur   io.ReadCloser
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for {
		if c.cur == nil {
			if c.idx >= len(c.names) {
				return 0, io.EOF
			}
			f, err := os.Open(filepath.Join(c.dir, c.names[c.idx]))
			c.idx++
			if err != nil {
				return 0, fmt.Errorf("open chunk %s: %w", c.names[c.idx-1], err)
			}
			c.cur = f
		}
		n, err := c.cur.Read(p)
		if err == io.EOF {
			_ = c.cur.Close()
			c.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

// checkChunkTotal enforces the bundle cap across stored chunks; on
// overflow the whole session is dropped so a retry starts clean.
func (s *SourceStore) checkChunkTotal(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var total int64
	for _, e := range ents {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "chunk-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
	}
	if total > s.maxBytes {
		os.RemoveAll(dir)
		s.forgetChunkDir(dir)
		return ErrSourceTooLarge
	}
	return nil
}

// CompleteUpload concatenates the session's chunks in index order and
// promotes them through StageUpload. The chunk dir is always removed —
// a failed complete means the client re-uploads.
func (s *SourceStore) CompleteUpload(orgID, appName, uploadID, expectSHA string) (ref, buildDir string, err error) {
	dir, err := s.chunkDir(orgID, appName, uploadID)
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(dir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", "", fmt.Errorf("%w: no chunks for upload %q", ErrSourceNotFound, uploadID)
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "chunk-") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return "", "", fmt.Errorf("%w: no chunks for upload %q", ErrSourceNotFound, uploadID)
	}
	sort.Strings(names)
	defer s.forgetChunkDir(dir)
	return s.StageUpload(orgID, appName, expectSHA, &chunkReader{dir: dir, names: names})
}

// AbortUpload drops an in-flight chunk session.
func (s *SourceStore) AbortUpload(orgID, appName, uploadID string) {
	if dir, err := s.chunkDir(orgID, appName, uploadID); err == nil {
		os.RemoveAll(dir)
		s.forgetChunkDir(dir)
	}
}

// HashTarStream returns the sha256 hex of a tar stream — used by the CLI to
// declare the digest before upload.
func HashTarStream(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
