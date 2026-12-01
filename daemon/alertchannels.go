package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// AlertChannel is an org's webhook endpoint for alert-rule transitions.
// The secret signs payloads (X-SmallCloud-Signature-256, HMAC-SHA256) and
// is write-only through the API — GET never returns it.
type AlertChannel struct {
	OrgID  string `json:"org_id"`
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

var (
	ErrChannelMissing = errors.New("no alert channel for org")
	ErrInvalidChannel = errors.New("channel url must be http(s)")
)

// alertChannelsMu guards d.alertChannels — separate from metaMu so the
// transition callback (fired from the budget onState path) never contends
// with app-meta writes.
type alertChannelStore struct {
	mu       sync.RWMutex
	channels map[string]AlertChannel // keyed by org slug
}

func newAlertChannelStore() *alertChannelStore {
	return &alertChannelStore{channels: make(map[string]AlertChannel)}
}

func (s *alertChannelStore) set(orgID, rawURL, secret string) error {
	if !config.IsValidSlug(orgID) {
		return errors.New("org_id must be a valid lowercase alphanumeric slug")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ErrInvalidChannel
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels[orgID] = AlertChannel{OrgID: orgID, URL: u.String(), Secret: secret}
	return nil
}

func (s *alertChannelStore) get(orgID string) (AlertChannel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.channels[orgID]
	return c, ok
}

func (s *alertChannelStore) delete(orgID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.channels[orgID]; !ok {
		return false
	}
	delete(s.channels, orgID)
	return true
}

// list returns channels with secrets stripped — safe for API reads.
func (s *alertChannelStore) list() []AlertChannel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AlertChannel, 0, len(s.channels))
	for _, c := range s.channels {
		out = append(out, AlertChannel{OrgID: c.OrgID, URL: c.URL})
	}
	return out
}

func (s *alertChannelStore) snapshot() map[string]AlertChannel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]AlertChannel, len(s.channels))
	for k, c := range s.channels {
		out[k] = c
	}
	return out
}

func (s *alertChannelStore) restore(m map[string]AlertChannel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels = make(map[string]AlertChannel, len(m))
	for k, c := range m {
		s.channels[k] = c
	}
}

// notifyAlertTransition posts a signed webhook for an alert-rule edge.
// Runs in a goroutine from the AlertEngine transition callback — channel
// lookup is cheap; delivery failures are audited, never propagated.
func (d *Daemon) notifyAlertTransition(rule AlertRule, appName string, value float64, resolved bool) {
	ch, ok := d.alertChannels.get(rule.OrgID)
	if !ok {
		return
	}
	event := "alert_fired"
	if resolved {
		event = "alert_resolved"
	}
	payload := WebhookPayload{
		Event:     event,
		OrgID:     rule.OrgID,
		AppName:   appName,
		RuleID:    rule.ID,
		Metric:    rule.Metric,
		Op:        rule.Op,
		Threshold: rule.Threshold,
		Value:     value,
		Severity:  rule.Severity,
		Timestamp: time.Now().UTC(),
	}
	notifier := &WebhookNotifier{URL: ch.URL, Secret: ch.Secret, MaxRetries: 2}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := notifier.Notify(ctx, payload); err != nil {
			d.audit.Record(AuditEvent{
				Type:    "alert_notify_failed",
				OrgID:   rule.OrgID,
				AppName: appName,
				Detail:  fmt.Sprintf("rule=%s event=%s: %v", rule.ID, event, err),
			})
		}
	}()
}

// --- HTTP handlers --------------------------------------------------------

func (d *Daemon) handleAlertChannelGet(w http.ResponseWriter, r *http.Request) {
	orgID := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if orgID == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "org_id required")
		return
	}
	ch, ok := d.alertChannels.get(orgID)
	if !ok {
		writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", ErrChannelMissing.Error())
		return
	}
	// Never return the secret.
	writeHTTPJSON(w, http.StatusOK, AlertChannel{OrgID: ch.OrgID, URL: ch.URL})
}

func (d *Daemon) handleAlertChannelPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrgID  string `json:"org_id"`
		URL    string `json:"url"`
		Secret string `json:"secret"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	// Empty secret keeps the previously configured one — callers rotate
	// the URL without re-supplying the signing secret.
	if req.Secret == "" {
		if prev, ok := d.alertChannels.get(req.OrgID); ok {
			req.Secret = prev.Secret
		}
	}
	if err := d.alertChannels.set(req.OrgID, req.URL, req.Secret); err != nil {
		if errors.Is(err, ErrInvalidChannel) {
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
			return
		}
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		return
	}
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "alert_channel_set", OrgID: req.OrgID,
		Detail: "url=" + req.URL})
	ch, _ := d.alertChannels.get(req.OrgID)
	writeHTTPJSON(w, http.StatusOK, AlertChannel{OrgID: ch.OrgID, URL: ch.URL})
}

func (d *Daemon) handleAlertChannelDelete(w http.ResponseWriter, r *http.Request) {
	orgID := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if orgID == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "org_id required")
		return
	}
	if !d.alertChannels.delete(orgID) {
		writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", ErrChannelMissing.Error())
		return
	}
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "alert_channel_deleted", OrgID: orgID})
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deleted": orgID})
}
