package cp

import (
	"fmt"
	"net/http"
	"time"
)

// ManagedBucket is CP's per-org Litestream replica destination — a
// scoped credential pair + a path template under the managed bucket.
// CP-2 credentials are minted strings standing in for real scoped IAM;
// swapping in STS/IAM calls changes only ProvisionBucket.
type ManagedBucket struct {
	OrgID       string `json:"org_id"`
	Bucket      string `json:"bucket"` // e.g. "sc-managed"
	Region      string `json:"region"`
	AccessKey   string `json:"access_key"`
	SecretKey   string `json:"secret_key"`
	Provisioned string `json:"provisioned"`
}

// ReplicaURLFor renders the per-app replica destination — consumed by the
// daemon as appMeta.replica_url, which activates the EXP-E supervisor +
// S3 CAS lease automatically.
func (b *ManagedBucket) ReplicaURLFor(orgName, appName string) string {
	return fmt.Sprintf("s3://%s/%s/%s", b.Bucket, orgName, appName)
}

// ProvisionBucket lazily mints the org's managed bucket once.
func (s *Store) ProvisionBucket(orgID string) *ManagedBucket {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buckets == nil {
		s.buckets = make(map[string]ManagedBucket)
	}
	if b, ok := s.buckets[orgID]; ok {
		out := b
		return &out
	}
	access, _ := mintSecretWithPrefix("scak")
	secret, _ := mintSecretWithPrefix("scsk")
	b := ManagedBucket{
		OrgID:       orgID,
		Bucket:      "sc-managed",
		Region:      "us-east-1",
		AccessKey:   access,
		SecretKey:   secret,
		Provisioned: time.Now().UTC().Format(time.RFC3339),
	}
	s.buckets[orgID] = b
	s.persistLocked()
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
// provisioned on first pull. Daemon-authed like the tunnel endpoints.
func (s *Server) handleDaemonBucket(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	b := s.store.ProvisionBucket(d.OrgID)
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
