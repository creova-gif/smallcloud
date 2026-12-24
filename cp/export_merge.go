package cp

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Multi-daemon org export (MOAT-SWITCH-03): orgs may place apps across
// several linked daemons, but the export bundle is per-daemon. This file
// fans the export request out to every online org daemon, collects each
// daemon's uploaded bundle, and merges them into one tar.gz the customer
// can offboard with. Daemons that cannot be reached are declared in the
// merged manifest (unreachable_daemons + partial:true) — a partial
// export that says so beats a silent single-daemon subset.

// serveMergedExport handles GET /v1/export for orgs whose apps may live
// on more than one daemon. online is sorted by ID (deterministic merge
// priority: lowest daemon ID wins app collisions); unreachable lists
// placement-owning daemons that are offline.
func (s *Server) serveMergedExport(w http.ResponseWriter, r *http.Request,
	org *Org, online []*LinkedDaemon, unreachable []string) {

	type result struct {
		daemon  *LinkedDaemon
		tokenID string
		path    string
		err     error
	}
	results := make([]result, len(online))
	var wg sync.WaitGroup
	for i, d := range online {
		wg.Add(1)
		go func(i int, d *LinkedDaemon) {
			defer wg.Done()
			tokenID, path, err := s.requestDaemonExport(r.Context(), org, d)
			results[i] = result{daemon: d, tokenID: tokenID, path: path, err: err}
		}(i, d)
	}
	wg.Wait()

	// Merge sources in daemon-ID order (online is pre-sorted). Tokens
	// stay alive until after the merge — finishExportToken deletes the
	// staged bundle file.
	var sources []exportBundleSource
	var tokenIDs []string
	failed := append([]string(nil), unreachable...)
	for _, res := range results {
		tokenIDs = append(tokenIDs, res.tokenID)
		if res.err != nil || res.path == "" {
			failed = append(failed, res.daemon.ID)
			continue
		}
		sources = append(sources, exportBundleSource{daemonID: res.daemon.ID, path: res.path})
	}
	sort.Strings(failed)
	finishTokens := func() {
		for _, id := range tokenIDs {
			s.finishExportToken(id)
		}
	}

	if len(sources) == 0 {
		finishTokens()
		writeErr(w, http.StatusBadGateway, "no org daemon produced an export bundle")
		return
	}

	dir, err := s.exportDirPath()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "export dir unavailable")
		return
	}
	mergedPath := filepath.Join(dir, "merged-"+newID("exp"))
	manifest, err := mergeExportBundles(sources, org, failed, mergedPath)
	for _, src := range sources {
		_ = os.Remove(src.path)
	}
	finishTokens()
	if err != nil {
		_ = os.Remove(mergedPath)
		writeErr(w, http.StatusBadGateway, "merge export bundles: "+err.Error())
		return
	}
	_ = manifest

	f, err := os.Open(mergedPath)
	if err != nil {
		_ = os.Remove(mergedPath)
		writeErr(w, http.StatusBadGateway, "merged export unavailable")
		return
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(mergedPath)
	}()
	if st, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", st.Size()))
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="%s-export.tar.gz"`, org.Name))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// requestDaemonExport runs the single-daemon export flow (mint token →
// tunnel task → daemon push-upload) and returns the stored bundle path.
// The caller owns the token record (finishExportToken) and file.
func (s *Server) requestDaemonExport(ctx context.Context, org *Org, daemon *LinkedDaemon) (string, string, error) {
	tokenID := s.mintExportToken(daemon.ID, org)
	task := TunnelTask{
		ID:     newID("task"),
		Method: http.MethodGet,
		Path:   "/v1/export?org_id=" + url.QueryEscape(org.Name),
		Headers: map[string]string{
			"Authorization":    "Bearer " + daemon.RelaySecret,
			exportUploadHeader: tokenID,
			"Accept":           "application/gzip",
		},
	}
	ch, err := s.store.Enqueue(daemon.ID, task)
	if err != nil {
		return tokenID, "", err
	}
	select {
	case res := <-ch:
		if res.Error != "" {
			return tokenID, "", errors.New(res.Error)
		}
		if res.Status != http.StatusOK {
			msg := strings.TrimSpace(string(res.Body))
			if msg == "" {
				msg = fmt.Sprintf("daemon returned %d", res.Status)
			}
			return tokenID, "", errors.New(msg)
		}
		path := s.exportBundlePath(tokenID)
		if path == "" {
			return tokenID, "", errors.New("daemon reported export but no upload arrived")
		}
		return tokenID, path, nil
	case <-time.After(relayLongMs):
		s.store.CancelTask(task.ID)
		return tokenID, "", errors.New(ErrTaskTimeout.Error())
	case <-ctx.Done():
		s.store.CancelTask(task.ID)
		return tokenID, "", ctx.Err()
	}
}

// exportBundleSource is one daemon's uploaded export bundle awaiting merge.
type exportBundleSource struct {
	daemonID string
	path     string
}

// mergedExportManifest mirrors the daemon bundle manifest (version "1"
// stays valid for VerifyExportBundle) plus merge provenance fields.
type mergedExportManifest struct {
	Version            string           `json:"version"`
	CreatedAt          time.Time        `json:"created_at"`
	OrgID              string           `json:"org_id"`
	Apps               []mergedAppEntry `json:"apps"`
	AuditEvents        int              `json:"audit_events"`
	Bindings           int              `json:"bindings"`
	Sources            []string         `json:"sources"`
	UnreachableDaemons []string         `json:"unreachable_daemons,omitempty"`
	AppCollisions      []string         `json:"app_collisions,omitempty"`
	Partial            bool             `json:"partial"`
}

type mergedAppEntry struct {
	AppName    string          `json:"app_name"`
	HasReplica bool            `json:"has_replica"`
	Snapshot   json.RawMessage `json:"snapshot,omitempty"`
	DaemonID   string          `json:"daemon_id,omitempty"`
}

// sourceManifest is the subset of the daemon manifest the merge needs.
type sourceManifest struct {
	Version     string `json:"version"`
	OrgID       string `json:"org_id"`
	AuditEvents int    `json:"audit_events"`
	Bindings    int    `json:"bindings"`
	Apps        []struct {
		AppName    string          `json:"app_name"`
		HasReplica bool            `json:"has_replica"`
		Snapshot   json.RawMessage `json:"snapshot,omitempty"`
	} `json:"apps"`
}

// mergeExportBundles streams each source tar.gz and writes one merged
// tar.gz at destPath. Entry policy:
//   - manifest.json / audit.jsonl / bindings.json are rebuilt from all
//     sources (audit events merge-sorted by timestamp).
//   - apps/<app>/ dirs: first source (daemon-ID order) wins; later
//     duplicates are dropped and recorded as collisions.
//   - any other top-level entry: first source wins.
func mergeExportBundles(sources []exportBundleSource, org *Org,
	unreachable []string, destPath string) (mergedExportManifest, error) {

	var manifest mergedExportManifest
	manifest.Version = "1"
	manifest.CreatedAt = time.Now().UTC()
	manifest.OrgID = org.ID
	manifest.UnreachableDaemons = unreachable
	manifest.Partial = len(unreachable) > 0

	type auditLine struct {
		raw json.RawMessage
		ts  time.Time
		ord int // global sequence for stable ties
	}
	var auditLines []auditLine
	bindingsByRepo := map[string]json.RawMessage{}
	var bindingKeys []string
	appEntries := map[string]mergedAppEntry{}
	var appOrder []string
	writtenTop := map[string]bool{}
	collisionSet := map[string]bool{}
	ord := 0

	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return manifest, fmt.Errorf("mkdir %q: %w", destDir, err)
	}
	tmp, err := os.CreateTemp(destDir, ".tmp-merge-*")
	if err != nil {
		return manifest, fmt.Errorf("create temp merge file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	gzw := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gzw)
	copyEntry := func(hdr *tar.Header, r io.Reader) error {
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := io.Copy(tw, r)
		return err
	}

	for _, src := range sources {
		f, err := os.Open(src.path)
		if err != nil {
			cleanup()
			_ = tmp.Close()
			return manifest, fmt.Errorf("open source bundle %s: %w", src.daemonID, err)
		}
		gzr, err := gzip.NewReader(f)
		if err != nil {
			_ = f.Close()
			cleanup()
			_ = tmp.Close()
			return manifest, fmt.Errorf("source bundle %s is not gzip: %w", src.daemonID, err)
		}
		tr := tar.NewReader(gzr)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = gzr.Close()
				_ = f.Close()
				cleanup()
				_ = tmp.Close()
				return manifest, fmt.Errorf("read source bundle %s: %w", src.daemonID, err)
			}
			name := hdr.Name
			switch {
			case name == "manifest.json":
				data, err := io.ReadAll(io.LimitReader(tr, 4<<20))
				if err != nil {
					break
				}
				var sm sourceManifest
				// Daemon manifests key org_id by the tenant slug (org.Name);
				// accept the CP org ID too for forward compatibility.
				if json.Unmarshal(data, &sm) == nil &&
					(sm.OrgID == org.Name || sm.OrgID == org.ID) {
					for _, a := range sm.Apps {
						if _, seen := appEntries[a.AppName]; !seen {
							appEntries[a.AppName] = mergedAppEntry{
								AppName: a.AppName, HasReplica: a.HasReplica,
								Snapshot: a.Snapshot, DaemonID: src.daemonID,
							}
							appOrder = append(appOrder, a.AppName)
						} else {
							collisionSet[a.AppName] = true
						}
					}
					manifest.AuditEvents += sm.AuditEvents
					manifest.Bindings += sm.Bindings
				}
				continue
			case name == "audit.jsonl":
				data, err := io.ReadAll(io.LimitReader(tr, 64<<20))
				if err != nil {
					break
				}
				for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
					if strings.TrimSpace(line) == "" {
						continue
					}
					var probe struct {
						Timestamp time.Time `json:"timestamp"`
					}
					_ = json.Unmarshal([]byte(line), &probe)
					auditLines = append(auditLines, auditLine{
						raw: json.RawMessage(line), ts: probe.Timestamp, ord: ord,
					})
					ord++
				}
				continue
			case name == "bindings.json":
				data, err := io.ReadAll(io.LimitReader(tr, 4<<20))
				if err != nil {
					break
				}
				var binds []json.RawMessage
				if json.Unmarshal(data, &binds) == nil {
					for _, raw := range binds {
						var probe struct {
							Repo string `json:"repo"`
						}
						if json.Unmarshal(raw, &probe) != nil || probe.Repo == "" {
							continue
						}
						key := strings.ToLower(probe.Repo)
						if _, seen := bindingsByRepo[key]; !seen {
							bindingsByRepo[key] = raw
							bindingKeys = append(bindingKeys, key)
						}
					}
				}
				continue
			}
			// App-dir collision: entries under apps/<app>/ from a source
			// that lost the app (earlier daemon in merge order) are
			// drained, not copied. The per-source manifest is parsed
			// before its app entries, so appEntries is populated.
			if strings.HasPrefix(name, "apps/") {
				parts := strings.SplitN(name, "/", 3)
				if len(parts) >= 2 {
					appName := parts[1]
					if entry, claimed := appEntries[appName]; claimed && entry.DaemonID != src.daemonID {
						collisionSet[appName] = true
						if _, err := io.Copy(io.Discard, tr); err != nil {
							break
						}
						continue
					}
				}
			}
			// Other top-level entries: first source wins, deduped by
			// exact entry name.
			if !strings.HasPrefix(name, "apps/") {
				if writtenTop[name] {
					if _, err := io.Copy(io.Discard, tr); err != nil {
						break
					}
					continue
				}
				writtenTop[name] = true
			}
			if err := copyEntry(hdr, tr); err != nil {
				_ = gzr.Close()
				_ = f.Close()
				cleanup()
				_ = tmp.Close()
				return manifest, fmt.Errorf("write merged entry %q: %w", name, err)
			}
		}
		_ = gzr.Close()
		_ = f.Close()
	}

	// Rebuild the three merged metadata files.
	sort.SliceStable(auditLines, func(i, j int) bool {
		if auditLines[i].ts.Equal(auditLines[j].ts) {
			return auditLines[i].ord < auditLines[j].ord
		}
		return auditLines[i].ts.Before(auditLines[j].ts)
	})
	var auditBuf strings.Builder
	for _, l := range auditLines {
		auditBuf.Write(l.raw)
		auditBuf.WriteByte('\n')
	}

	// bindings: dedup by repo (case-insensitive), first source wins,
	// raw objects preserved verbatim.
	keys := append([]string(nil), bindingKeys...)
	sort.Strings(keys)
	var bindsOut strings.Builder
	bindsOut.WriteByte('[')
	for i, k := range keys {
		if i > 0 {
			bindsOut.WriteByte(',')
		}
		bindsOut.Write(bindingsByRepo[k])
	}
	bindsOut.WriteString("]\n")

	// Apps in sorted order for a deterministic manifest.
	sort.Strings(appOrder)
	for _, name := range appOrder {
		manifest.Apps = append(manifest.Apps, appEntries[name])
	}
	for c := range collisionSet {
		manifest.AppCollisions = append(manifest.AppCollisions, c)
	}
	sort.Strings(manifest.AppCollisions)
	for _, src := range sources {
		manifest.Sources = append(manifest.Sources, src.daemonID)
	}
	sort.Strings(manifest.Sources)
	manifest.AuditEvents = len(auditLines)
	manifest.Bindings = len(keys)

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		cleanup()
		_ = tmp.Close()
		return manifest, fmt.Errorf("marshal merged manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	modTime := manifest.CreatedAt
	writeStr := func(name, data string) error {
		hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: modTime, Typeflag: tar.TypeReg}
		return copyEntry(hdr, strings.NewReader(data))
	}
	if err := writeStr("manifest.json", string(manifestBytes)); err != nil {
		cleanup()
		_ = tmp.Close()
		return manifest, fmt.Errorf("write merged manifest: %w", err)
	}
	if err := writeStr("audit.jsonl", auditBuf.String()); err != nil {
		cleanup()
		_ = tmp.Close()
		return manifest, fmt.Errorf("write merged audit: %w", err)
	}
	if err := writeStr("bindings.json", bindsOut.String()); err != nil {
		cleanup()
		_ = tmp.Close()
		return manifest, fmt.Errorf("write merged bindings: %w", err)
	}

	if err := tw.Close(); err != nil {
		_ = gzw.Close()
		cleanup()
		_ = tmp.Close()
		return manifest, fmt.Errorf("close merged tar: %w", err)
	}
	if err := gzw.Close(); err != nil {
		cleanup()
		_ = tmp.Close()
		return manifest, fmt.Errorf("close merged gzip: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return manifest, fmt.Errorf("close merged file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		cleanup()
		return manifest, fmt.Errorf("chmod merged file: %w", err)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		cleanup()
		return manifest, fmt.Errorf("rename merged export: %w", err)
	}
	return manifest, nil
}
