package cp

import (
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// ManagedStorage configures the real object-storage backend behind
// managed replica buckets — an operator-provisioned S3 (or S3-compatible)
// bucket plus credentials scoped to it. When unset, ProvisionBucket
// reports no bucket: daemons keep their BYO replica_url instead of
// receiving placeholder credentials that cannot reach real storage.
// Tenant isolation is the per-org path prefix (<bucket>/<org>/<app>);
// per-org IAM users are a future STS/IAM integration.
type ManagedStorage struct {
	Bucket    string // real bucket name, e.g. "smallcloud-replicas"
	Region    string // AWS region; ignored by most S3-compatible endpoints
	Endpoint  string // optional S3-compatible endpoint (MinIO, R2, …)
	AccessKey string
	SecretKey string
}

// Configured reports whether the backend has everything litestream needs.
func (m *ManagedStorage) Configured() bool {
	return m != nil && m.Bucket != "" && m.AccessKey != "" && m.SecretKey != ""
}

// ManagedBucket is CP's per-org Litestream replica destination — the
// org's path prefix under the managed bucket plus the storage
// credentials needed to reach it.
type ManagedBucket struct {
	OrgID       string `json:"org_id"`
	Bucket      string `json:"bucket"`
	Region      string `json:"region"`
	Endpoint    string `json:"endpoint,omitempty"`
	AccessKey   string `json:"access_key"`
	SecretKey   string `json:"secret_key"`
	Provisioned string `json:"provisioned"`
}

// ReplicaURLFor renders the per-app replica destination — consumed by the
// daemon as appMeta.replica_url, which activates the EXP-E supervisor +
// S3 CAS lease automatically. S3-compatible endpoints carry their
// connection params in the URL query (litestream s3 replica options).
func (b *ManagedBucket) ReplicaURLFor(orgName, appName string) string {
	u := fmt.Sprintf("s3://%s/%s/%s", b.Bucket, orgName, appName)
	q := url.Values{}
	if b.Endpoint != "" {
		q.Set("endpoint", b.Endpoint)
		q.Set("force-path-style", "true")
	}
	if b.Region != "" {
		q.Set("region", b.Region)
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// ProvisionBucket returns the org's managed bucket record, creating it
// from the configured backend on first pull. Returns nil when no real
// storage backend is configured — callers must treat that as "managed
// replicas unavailable", never as a cue to mint placeholder credentials.
// The stored record tracks the live config so credential rotation takes
// effect on the next pull.
func (s *Store) ProvisionBucket(orgID string, ms *ManagedStorage) *ManagedBucket {
	if ms == nil || !ms.Configured() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buckets == nil {
		s.buckets = make(map[string]ManagedBucket)
	}
	if b, ok := s.buckets[orgID]; ok &&
		b.Bucket == ms.Bucket && b.Endpoint == ms.Endpoint && b.AccessKey == ms.AccessKey {
		out := b
		return &out
	}
	b := ManagedBucket{
		OrgID:       orgID,
		Bucket:      ms.Bucket,
		Region:      ms.Region,
		Endpoint:    ms.Endpoint,
		AccessKey:   ms.AccessKey,
		SecretKey:   ms.SecretKey,
		Provisioned: time.Now().UTC().Format(time.RFC3339),
	}
	s.buckets[orgID] = b
	_ = s.persistLocked()
	out := b
	return &out
}

// BucketFor returns the org's provisioned bucket, if any.
func (s *Store) BucketFor(orgID string) *ManagedBucket {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[orgID]
	if !ok {
		return nil
	}
	out := b
	return &out
}

// handleDaemonBucket lets a linked daemon pull its org's managed bucket —
// provisioned on first pull when a storage backend is configured.
// Daemon-authed like the tunnel endpoints.
func (s *Server) handleDaemonBucket(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// The managed bucket credential pair is bucket-wide: it can read and
	// write every org's <org>/<app> replica prefix, not just this daemon's.
	// Hand it only to operator-run hosted daemons, or to linked daemons
	// when the operator explicitly opted into shared credentials —
	// a customer-controlled daemon must never receive them silently.
	if org := s.store.OrgByID(d.OrgID); org == nil ||
		(org.Compute != "hosted" && !s.sharedBucketCreds) {
		writeErr(w, http.StatusNotFound, "managed replica storage not configured")
		return
	}
	b := s.store.ProvisionBucket(d.OrgID, s.managed)
	if b == nil {
		writeErr(w, http.StatusNotFound, "managed replica storage not configured")
		return
	}
	org := s.store.OrgByID(d.OrgID)
	orgName := d.OrgID
	if org != nil {
		orgName = org.Name
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bucket":               b,
		"org_name":             orgName,
		"replica_url_template": b.ReplicaURLFor(orgName, "{app}"),
	})
}
