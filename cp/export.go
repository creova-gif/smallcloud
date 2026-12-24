package cp

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// exportTokenTTL bounds how long a minted upload capability stays
	// valid — long enough for a slow daemon to build + stream a large
	// bundle, short enough that a leaked token is near-useless.
	exportTokenTTL = 10 * time.Minute
	// maxExportUploadBytes caps one org export bundle. Snapshot-heavy
	// orgs can be large; 4GiB is generous for v1 (chunked upload is the
	// documented escape hatch if ever needed).
	maxExportUploadBytes = 4 << 30
	// exportUploadHeader carries the single-use upload token from CP to
	// daemon inside the relayed task's headers.
	exportUploadHeader = "X-Smallcloud-Export-Upload"
	// exportTokenHeader carries that token back on the daemon→CP upload.
	exportTokenHeader = "X-Export-Token"
	// exportFileTTL sweeps uploads whose task result never arrived
	// (daemon crash after upload, customer disconnect mid-relay).
	exportFileTTL = time.Hour
)

// exportToken is a single-use upload capability minted per CP-side
// export request. It binds the upload to one daemon + one org so a
// token leaked from one request cannot be replayed for another.
type exportToken struct {
	ID        string
	DaemonID  string
	OrgID     string
	OrgName   string
	ExpiresAt time.Time
	CreatedAt time.Time
	Path      string // set once the upload lands
	Used      bool   // set when the upload endpoint accepts a body
}

// mintExportToken records a capability and opportunistically sweeps
// expired tokens (and their orphaned bundle files).
func (s *Server) mintExportToken(daemonID string, org *Org) string {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	s.sweepExportTokensLocked()
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	tok := &exportToken{
		ID: "exp_" + hex.EncodeToString(raw), DaemonID: daemonID,
		OrgID: org.ID, OrgName: org.Name,
		ExpiresAt: time.Now().Add(exportTokenTTL), CreatedAt: time.Now(),
	}
	s.exportTokens[tok.ID] = tok
	return tok.ID
}

// claimExportToken atomically validates and consumes an upload
// capability: token must exist, belong to this daemon, be unexpired,
// and not yet used. Single lock hold — no validate-then-claim race.
func (s *Server) claimExportToken(daemonID, tokenID string) *exportToken {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	tok, ok := s.exportTokens[tokenID]
	if !ok || tok.DaemonID != daemonID || tok.Used || time.Now().After(tok.ExpiresAt) {
		return nil
	}
	tok.Used = true
	return tok
}

// setExportPath records where the uploaded bundle landed.
func (s *Server) setExportPath(tokenID, path string) {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	if tok, ok := s.exportTokens[tokenID]; ok {
		tok.Path = path
	}
}

// exportBundlePath resolves the stored bundle for a completed export
// request. The token record survives "Used" so the serving handler can
// still find the file after the upload consumed the capability.
func (s *Server) exportBundlePath(tokenID string) string {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	if tok, ok := s.exportTokens[tokenID]; ok {
		return tok.Path
	}
	return ""
}

// finishExportToken deletes the stored bundle and drops the record —
// called once the customer response has been served (or abandoned).
func (s *Server) finishExportToken(tokenID string) {
	s.exportMu.Lock()
	tok, ok := s.exportTokens[tokenID]
	if ok {
		delete(s.exportTokens, tokenID)
	}
	s.exportMu.Unlock()
	if ok && tok.Path != "" {
		_ = os.Remove(tok.Path)
	}
}

// sweepExportTokensLocked drops expired tokens and removes any bundle
// files they left behind. Caller holds exportMu.
func (s *Server) sweepExportTokensLocked() {
	now := time.Now()
	for id, tok := range s.exportTokens {
		expired := now.After(tok.ExpiresAt)
		stale := tok.Path != "" && now.Sub(tok.CreatedAt) > exportFileTTL
		if !expired && !stale {
			continue
		}
		delete(s.exportTokens, id)
		if tok.Path != "" {
			_ = os.Remove(tok.Path)
		}
	}
}

// exportDirPath returns the upload directory, creating it 0700 on
// first use. Exports contain customer data — keep it owner-only.
func (s *Server) exportDirPath() (string, error) {
	dir := s.exportDir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "smallcloud-exports")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// handleExport serves GET /v1/export?org_id= — the hosted offboarding
// path (MOAT-SWITCH-03, ADR-015). The bundle itself never crosses the
// size-capped tunnel: the daemon streams it to /v1/tunnel/export-upload
// and this handler relays the stored file to the customer.
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	ref := r.URL.Query().Get("org_id")
	if ref == "" {
		ref = r.URL.Query().Get("org")
	}
	org := s.store.OrgForAccount(acct.ID, ref)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	if org.Compute == "hosted" && !s.hostedEnabled {
		writeErr(w, http.StatusNotImplemented,
			"hosted compute requires compute isolation (THREAT_MODEL §4.2) — gate not lifted")
		return
	}
	online := s.store.OnlineDaemonsForOrg(org.ID)
	if len(online) == 0 {
		writeErr(w, http.StatusServiceUnavailable, "no online daemon linked to org")
		return
	}
	// Daemons that own a recorded placement but are offline can't be
	// queried — declare them so the merged manifest can mark the export
	// partial instead of silently omitting their apps (MOAT-SWITCH-03).
	onlineIDs := make(map[string]bool, len(online))
	for _, d := range online {
		onlineIDs[d.ID] = true
	}
	var unreachable []string
	seenOffline := map[string]bool{}
	for _, p := range s.store.PlacementsForOrg(org.ID) {
		if !onlineIDs[p.DaemonID] && !seenOffline[p.DaemonID] {
			seenOffline[p.DaemonID] = true
			unreachable = append(unreachable, p.DaemonID)
		}
	}

	// Fast path: single online daemon and nothing expected offline —
	// serve its bundle verbatim (byte-identical to the pre-merge flow).
	if len(online) == 1 && len(unreachable) == 0 {
		s.serveSingleDaemonExport(w, r, org, online[0])
		return
	}
	s.serveMergedExport(w, r, org, online, unreachable)
}

// serveSingleDaemonExport is the original single-daemon export flow:
// mint upload token → tunnel task → daemon push-upload → serve file.
func (s *Server) serveSingleDaemonExport(w http.ResponseWriter, r *http.Request, org *Org, daemon *LinkedDaemon) {
	tokenID := s.mintExportToken(daemon.ID, org)
	defer s.finishExportToken(tokenID)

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
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	select {
	case res := <-ch:
		if res.Error != "" {
			writeErr(w, http.StatusBadGateway, res.Error)
			return
		}
		if res.Status != http.StatusOK {
			// Daemon-side failure (e.g. older daemon that ignores the
			// upload header and overflows the relay cap) — surface its
			// error body rather than a bare status.
			msg := strings.TrimSpace(string(res.Body))
			if msg == "" {
				msg = fmt.Sprintf("daemon returned %d", res.Status)
			}
			writeErr(w, http.StatusBadGateway, msg)
			return
		}
		path := s.exportBundlePath(tokenID)
		if path == "" {
			writeErr(w, http.StatusBadGateway, "daemon reported export but no upload arrived")
			return
		}
		f, err := os.Open(path)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "export bundle unavailable")
			return
		}
		defer f.Close()
		if st, err := f.Stat(); err == nil {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", st.Size()))
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition",
			fmt.Sprintf(`attachment; filename="%s-export.tar.gz"`, org.Name))
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, f)
	case <-time.After(relayLongMs):
		s.store.CancelTask(task.ID)
		writeErr(w, http.StatusGatewayTimeout, ErrTaskTimeout.Error())
	case <-r.Context().Done():
		s.store.CancelTask(task.ID)
		return
	}
}

// handleExportUpload accepts a daemon's streamed export bundle. Auth is
// the daemon's tunnel credential plus the single-use token minted for
// this export — the token binds daemon+org and dies on first use.
func (s *Server) handleExportUpload(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	tokenID := strings.TrimSpace(r.Header.Get(exportTokenHeader))
	if tokenID == "" {
		writeErr(w, http.StatusBadRequest, "export token required")
		return
	}
	tok := s.claimExportToken(d.ID, tokenID)
	if tok == nil {
		writeErr(w, http.StatusForbidden, "invalid, expired, or already-used export token")
		return
	}

	dir, err := s.exportDirPath()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "export storage unavailable")
		return
	}
	// Write to a .part file and rename on success — the serving handler
	// must never observe a partially-uploaded bundle.
	tmp, err := os.CreateTemp(dir, tokenID+"-*.part")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "export storage unavailable")
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	n, copyErr := io.Copy(tmp, http.MaxBytesReader(w, r.Body, maxExportUploadBytes))
	closeErr := tmp.Close()
	if copyErr != nil {
		status := http.StatusBadRequest
		if strings.Contains(copyErr.Error(), "request body too large") {
			status = http.StatusRequestEntityTooLarge
		} else {
			status = http.StatusInternalServerError
		}
		writeErr(w, status, fmt.Sprintf("export upload failed after %d bytes", n))
		return
	}
	if closeErr != nil {
		writeErr(w, http.StatusInternalServerError, "export storage write failed")
		return
	}
	finalPath := filepath.Join(dir, tokenID+".tar.gz")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		writeErr(w, http.StatusInternalServerError, "export storage write failed")
		return
	}
	s.setExportPath(tokenID, finalPath)

	writeJSON(w, http.StatusOK, map[string]any{
		"stored": true, "bytes": n, "org_id": tok.OrgID,
	})
}
