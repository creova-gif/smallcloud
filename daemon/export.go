package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// cloudExportUploadHeader is set by the CP on a relayed /v1/export task
// (ADR-015): its value is a single-use upload token. When present, the
// daemon streams the finished bundle to the CP's export-upload endpoint
// instead of returning it through the size-capped tunnel.
const cloudExportUploadHeader = "X-Smallcloud-Export-Upload"

// exportUploadClient bounds the daemon→CP bundle push. Exports are
// rare and can be GiB-scale on slow links — 30min is deliberately
// generous; the CP side caps the body at 4GiB regardless.
var exportUploadClient = &http.Client{Timeout: 30 * time.Minute}

// uploadExportBundle streams a finished export bundle to the CP's
// /v1/tunnel/export-upload endpoint, authenticated with this daemon's
// tunnel credential plus the single-use token the CP minted for this
// export request.
func (d *Daemon) uploadExportBundle(ctx context.Context, srcPath, token string) (int64, error) {
	link := d.cloudLinkSnapshot()
	if link == nil || strings.TrimSpace(link.CPURL) == "" {
		return 0, errors.New("daemon is not linked to a control plane")
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, fmt.Errorf("open export bundle: %w", err)
	}
	defer f.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(link.CPURL, "/")+"/v1/tunnel/export-upload", f)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	req.Header.Set("X-Export-Token", token)
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := exportUploadClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("upload to control plane: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return 0, fmt.Errorf("control plane rejected upload (%d): %s",
			resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Stored bool  `json:"stored"`
		Bytes  int64 `json:"bytes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || !out.Stored {
		return 0, fmt.Errorf("bad upload response: %v", err)
	}
	return out.Bytes, nil
}

// Org export (MOAT-SWITCH-03): one-command offboarding bundle —
// audit history, snapshot lineage, app configs (incl. env — the
// customer's own secrets), repo bindings, and per-app replica.db
// files in the same verifiable layout `smallcloud backup` produces.
//
// Bundle layout (tar.gz):
//
//	manifest.json                  ExportManifest — versions + per-app inventory
//	audit.jsonl                    org's audit events, oldest→newest
//	bindings.json                  repo bindings for the org
//	apps/<app>/app.json            AppMeta (deploy-shaped config + env)
//	apps/<app>/backup/manifest.json    BackupManifest (same schema as /v1/backup)
//	apps/<app>/backup/replica.db       live replica snapshot
//	apps/<app>/backup/replica.db.sha256
//
// Shadow replicas (edge P3a) are excluded — they are derivatives of
// another node's app, not tenant data. Preview apps are included:
// their state is the tenant's.

const exportManifestVersion = "1"

type ExportAppEntry struct {
	AppName    string            `json:"app_name"`
	HasReplica bool              `json:"has_replica"`
	Snapshot   *SnapshotMetadata `json:"snapshot,omitempty"`
}

type ExportManifest struct {
	Version     string           `json:"version"`
	CreatedAt   time.Time        `json:"created_at"`
	OrgID       string           `json:"org_id"`
	Apps        []ExportAppEntry `json:"apps"`
	AuditEvents int              `json:"audit_events"`
	Bindings    int              `json:"bindings"`
}

// ExportOrgBundle writes the org export to destPath atomically
// (temp + rename, same posture as ExportBackupBundle).
func ExportOrgBundle(d *Daemon, orgID, destPath string) (ExportManifest, error) {
	if d == nil {
		return ExportManifest{}, errors.New("daemon is required")
	}
	if !config.IsValidSlug(orgID) {
		return ExportManifest{}, errors.New("org_id must be a valid lowercase alphanumeric slug")
	}
	if strings.TrimSpace(destPath) == "" {
		return ExportManifest{}, errors.New("destPath is required")
	}

	now := time.Now().UTC()
	manifest := ExportManifest{Version: exportManifestVersion, CreatedAt: now, OrgID: orgID}

	// Collect app metas for the org (sorted for determinism).
	d.metaMu.RLock()
	var metas []AppMeta
	for _, m := range d.appMeta {
		if m.OrgID == orgID && !m.Shadow {
			metas = append(metas, m)
		}
	}
	d.metaMu.RUnlock()
	sort.Slice(metas, func(i, j int) bool { return metas[i].AppName < metas[j].AppName })

	bindings := make([]RepoBinding, 0)
	for _, b := range d.ListBindings() {
		if b.OrgID == orgID {
			bindings = append(bindings, b)
		}
	}
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Repo < bindings[j].Repo })

	// Audit events for the org, oldest→newest (Snapshot order).
	var auditEvents []AuditEvent
	for _, ev := range d.Audit().Snapshot() {
		if ev.OrgID == orgID {
			auditEvents = append(auditEvents, ev)
		}
	}
	manifest.AuditEvents = len(auditEvents)
	manifest.Bindings = len(bindings)

	// Per-app inventory + snapshot metadata.
	for _, m := range metas {
		entry := ExportAppEntry{AppName: m.AppName}
		if d.Storage().HasReplica(orgID, m.AppName) {
			if snap, err := d.Storage().VerifySnapshot(orgID, m.AppName); err == nil {
				entry.HasReplica = true
				entry.Snapshot = &snap
			}
		}
		manifest.Apps = append(manifest.Apps, entry)
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return ExportManifest{}, fmt.Errorf("marshal export manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	auditBytes, err := marshalAuditJSONL(auditEvents)
	if err != nil {
		return ExportManifest{}, err
	}
	bindingsBytes, err := json.MarshalIndent(bindings, "", "  ")
	if err != nil {
		return ExportManifest{}, fmt.Errorf("marshal bindings: %w", err)
	}
	bindingsBytes = append(bindingsBytes, '\n')

	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return ExportManifest{}, fmt.Errorf("mkdir %q: %w", destDir, err)
	}
	tmp, err := os.CreateTemp(destDir, ".tmp-export-*")
	if err != nil {
		return ExportManifest{}, fmt.Errorf("create temp export file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if err := writeExportArchive(tmp, now, manifestBytes, auditBytes, bindingsBytes,
		d, orgID, metas); err != nil {
		_ = tmp.Close()
		cleanup()
		return ExportManifest{}, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return ExportManifest{}, fmt.Errorf("chmod export archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return ExportManifest{}, fmt.Errorf("close export archive: %w", err)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		cleanup()
		return ExportManifest{}, fmt.Errorf("rename export archive %q: %w", destPath, err)
	}

	d.Audit().Record(AuditEvent{
		Type: "org_exported", OrgID: orgID,
		Detail: fmt.Sprintf("apps=%d audit_events=%d bindings=%d",
			len(manifest.Apps), manifest.AuditEvents, manifest.Bindings),
	})
	d.persistNow()
	d.exportCount.Add(1)
	return manifest, nil
}

func marshalAuditJSONL(events []AuditEvent) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, ev := range events {
		if err := enc.Encode(ev); err != nil {
			return nil, fmt.Errorf("encode audit event: %w", err)
		}
	}
	return buf.Bytes(), nil
}

func writeExportArchive(w io.Writer, modTime time.Time,
	manifestBytes, auditBytes, bindingsBytes []byte,
	d *Daemon, orgID string, metas []AppMeta) error {

	gzw := gzip.NewWriter(w)
	tw := tar.NewWriter(gzw)
	fail := func(err error) error {
		_ = tw.Close()
		_ = gzw.Close()
		return err
	}

	if err := writeTarBytes(tw, "manifest.json", manifestBytes, 0o600, modTime); err != nil {
		return fail(err)
	}
	if err := writeTarBytes(tw, "audit.jsonl", auditBytes, 0o600, modTime); err != nil {
		return fail(err)
	}
	if err := writeTarBytes(tw, "bindings.json", bindingsBytes, 0o600, modTime); err != nil {
		return fail(err)
	}

	for _, m := range metas {
		prefix := "apps/" + m.AppName + "/"
		appBytes, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return fail(fmt.Errorf("marshal app meta %s: %w", m.AppName, err))
		}
		appBytes = append(appBytes, '\n')
		if err := writeTarBytes(tw, prefix+"app.json", appBytes, 0o600, modTime); err != nil {
			return fail(err)
		}
		if !d.Storage().HasReplica(orgID, m.AppName) {
			continue
		}
		snap, err := d.Storage().VerifySnapshot(orgID, m.AppName)
		if err != nil {
			return fail(fmt.Errorf("verify snapshot %s/%s: %w", orgID, m.AppName, err))
		}
		bmanifest := BackupManifest{
			Version: backupManifestVersion, CreatedAt: modTime,
			OrgID: orgID, AppName: m.AppName, Snapshot: &snap,
		}
		// Status is best-effort: shadow of live state at export time.
		if st, err := d.Status(orgID, m.AppName); err == nil {
			bmanifest.Status = st
		}
		bmBytes, err := json.MarshalIndent(bmanifest, "", "  ")
		if err != nil {
			return fail(err)
		}
		bmBytes = append(bmBytes, '\n')
		bp := prefix + "backup/"
		if err := writeTarBytes(tw, bp+"manifest.json", bmBytes, 0o600, modTime); err != nil {
			return fail(err)
		}
		replicaPath := d.Storage().replicaPath(orgID, m.AppName)
		if err := writeTarFile(tw, bp+"replica.db", replicaPath, 0o600); err != nil {
			return fail(err)
		}
		if err := writeTarBytes(tw, bp+"replica.db.sha256", []byte(snap.SHA256+"\n"), 0o600, modTime); err != nil {
			return fail(err)
		}
	}

	if err := tw.Close(); err != nil {
		_ = gzw.Close()
		return fmt.Errorf("close tar writer: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return fmt.Errorf("close gzip writer: %w", err)
	}
	return nil
}

// VerifyExportBundle sanity-checks an export archive: manifest parses,
// tenant slugs valid, and every declared app dir carries app.json.
// It does not re-hash replica.db payloads (per-app `backup` bundles
// already verify their own checksums).
func VerifyExportBundle(bundlePath string) (ExportManifest, error) {
	if strings.TrimSpace(bundlePath) == "" {
		return ExportManifest{}, errors.New("bundlePath is required")
	}
	f, err := os.Open(bundlePath)
	if err != nil {
		return ExportManifest{}, fmt.Errorf("open export bundle %q: %w", bundlePath, err)
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		return ExportManifest{}, fmt.Errorf("open gzip reader: %w", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)

	var manifest ExportManifest
	hasManifest := false
	appJSON := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ExportManifest{}, fmt.Errorf("read tar entry: %w", err)
		}
		cleanName, err := validateTarEntry(hdr)
		if err != nil {
			return ExportManifest{}, err
		}
		switch {
		case cleanName == "manifest.json":
			data, err := readBoundedTarEntry(tr, "manifest.json", maxManifestBytes)
			if err != nil {
				return ExportManifest{}, err
			}
			if err := json.Unmarshal(data, &manifest); err != nil {
				return ExportManifest{}, fmt.Errorf("decode manifest.json: %w", err)
			}
			hasManifest = true
		case strings.HasPrefix(cleanName, "apps/") && strings.HasSuffix(cleanName, "/app.json"):
			appJSON[strings.TrimSuffix(strings.TrimPrefix(cleanName, "apps/"), "/app.json")] = true
		default:
			// Drain remaining entries without buffering.
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return ExportManifest{}, fmt.Errorf("skip tar entry %q: %w", cleanName, err)
			}
		}
	}
	if err := gzr.Close(); err != nil {
		return ExportManifest{}, fmt.Errorf("verify gzip stream: %w", err)
	}
	if !hasManifest {
		return ExportManifest{}, errors.New("export bundle missing manifest.json")
	}
	if manifest.Version != exportManifestVersion {
		return ExportManifest{}, fmt.Errorf("unsupported export version %q", manifest.Version)
	}
	if !config.IsValidSlug(manifest.OrgID) {
		return ExportManifest{}, errors.New("export manifest has invalid org_id")
	}
	for _, a := range manifest.Apps {
		if !appJSON[a.AppName] {
			return ExportManifest{}, fmt.Errorf("export bundle missing apps/%s/app.json", a.AppName)
		}
	}
	return manifest, nil
}
