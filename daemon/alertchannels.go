package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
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

// ErrWebhookTargetBlocked rejects channel URLs pointing at loopback,
// private, or link-local addresses. Tenant-controlled webhook URLs are an
// SSRF surface: without this a scoped org token could aim alert POSTs at
// internal services. Set SMALLCLOUD_ALERT_WEBHOOK_ALLOW_PRIVATE=1 to
// permit them (self-hosted daemons whose alert endpoints live on the LAN).
var ErrWebhookTargetBlocked = errors.New("channel url targets a private or loopback address")

func webhookPrivateAllowed() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("SMALLCLOUD_ALERT_WEBHOOK_ALLOW_PRIVATE")), "1")
}

func isPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// checkWebhookTarget rejects literal private IPs outright and resolves
// hostnames best-effort — a name that resolves only to private space is
// blocked, while resolution failures pass through: webhookClient re-checks
// every resolved address at dial time, so an unresolvable or rebinding name
// cannot smuggle a private target past this guard.
func checkWebhookTarget(u *url.URL) error {
	if webhookPrivateAllowed() {
		return nil
	}
	host := u.Hostname()
	if host == "" {
		return ErrInvalidChannel
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateIP(ip) {
			return ErrWebhookTargetBlocked
		}
		return nil
	}
	if strings.EqualFold(host, "localhost") {
		return ErrWebhookTargetBlocked
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil // unresolvable now — the dial-time check in webhookClient still applies
	}
	for _, ip := range ips {
		if isPrivateIP(ip) {
			return ErrWebhookTargetBlocked
		}
	}
	return nil
}

// webhookClient returns an http.Client whose dialer resolves the target
// host, refuses private/loopback answers, and connects to a validated IP.
// Registration-time checks are advisory; this is the enforcement point —
// it closes both the DNS-failure fail-open and the rebinding window between
// check and delivery. TLS still verifies against the original hostname.
func webhookClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if webhookPrivateAllowed() {
					return dialer.DialContext(ctx, network, addr)
				}
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if ip := net.ParseIP(host); ip != nil {
					if isPrivateIP(ip) {
						return nil, ErrWebhookTargetBlocked
					}
					return dialer.DialContext(ctx, network, addr)
				}
				ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
				if err != nil {
					return nil, err
				}
				var lastErr error
				for _, ip := range ips {
					if isPrivateIP(ip) {
						continue
					}
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
					lastErr = err
				}
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, ErrWebhookTargetBlocked
			},
		},
	}
}

var (
	ErrChannelMissing = errors.New("no alert channel for org")
	ErrInvalidChannel = errors.New("channel url must be http(s)")
	ErrAlertMissing   = errors.New("alert rule not found")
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
	if err := checkWebhookTarget(u); err != nil {
		return err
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
	notifier := &WebhookNotifier{URL: ch.URL, Secret: ch.Secret, MaxRetries: 2, Client: webhookClient()}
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

// --- Daemon API (shared by HTTP handlers and the local CLI) ---------------

// ListAlertRules returns org rules with live firing state, catching up
// evaluation first so rules created after spend accumulation report
// correctly.
func (d *Daemon) ListAlertRules(orgID string) []AlertStatus {
	d.alertsForOrg(orgID)
	return d.alerts.List(orgID, func(appName string) (AppBudgetState, bool) {
		st, ok := d.budget.State(orgID, appName)
		return st, ok
	})
}

// PutAlertRule validates and persists a rule.
func (d *Daemon) PutAlertRule(r *AlertRule) (*AlertRule, error) {
	if err := ValidateAlertRule(r); err != nil {
		return nil, err
	}
	saved := d.alerts.Put(r)
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "alert_rule_set", OrgID: r.OrgID, AppName: r.AppName,
		Detail: fmt.Sprintf("rule=%s metric=%s op=%s threshold=%.2f", saved.ID, r.Metric, r.Op, r.Threshold)})
	return saved, nil
}

// DeleteAlertRule removes a rule by ID within the org.
func (d *Daemon) DeleteAlertRule(orgID, id string) error {
	if !d.alerts.Delete(orgID, id) {
		return fmt.Errorf("%w: %s", ErrAlertMissing, id)
	}
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "alert_rule_deleted", OrgID: orgID, Detail: "rule=" + id})
	return nil
}

// AlertChannelFor returns the org's channel (includes the secret —
// internal use only; API reads go through the stripped view).
func (d *Daemon) AlertChannelFor(orgID string) (AlertChannel, bool) {
	return d.alertChannels.get(orgID)
}

// PublicAlertChannel returns the channel with the secret stripped.
func (d *Daemon) PublicAlertChannel(orgID string) (AlertChannel, bool) {
	c, ok := d.alertChannels.get(orgID)
	if !ok {
		return AlertChannel{}, false
	}
	return AlertChannel{OrgID: c.OrgID, URL: c.URL}, true
}

// SetAlertChannel stores the org's webhook channel. An empty secret
// retains the previously configured one.
func (d *Daemon) SetAlertChannel(orgID, rawURL, secret string) error {
	if secret == "" {
		if prev, ok := d.alertChannels.get(orgID); ok {
			secret = prev.Secret
		}
	}
	if err := d.alertChannels.set(orgID, rawURL, secret); err != nil {
		return err
	}
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "alert_channel_set", OrgID: orgID,
		Detail: "url=" + auditSafeURL(rawURL)})
	return nil
}

// auditSafeURL reduces a webhook URL to scheme://host for audit logs.
// Webhook credentials live in the path (Slack/Discord hooks embed the
// token there), so the raw URL must never persist in state.json audit
// events.
func auditSafeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "(redacted)"
	}
	return u.Scheme + "://" + u.Host
}

// DeleteAlertChannel removes the org's channel.
func (d *Daemon) DeleteAlertChannel(orgID string) error {
	if !d.alertChannels.delete(orgID) {
		return ErrChannelMissing
	}
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "alert_channel_deleted", OrgID: orgID})
	return nil
}

// --- HTTP handlers --------------------------------------------------------

func (d *Daemon) handleAlertChannelGet(w http.ResponseWriter, r *http.Request) {
	orgID := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if orgID == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "org_id required")
		return
	}
	ch, ok := d.PublicAlertChannel(orgID)
	if !ok {
		writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", ErrChannelMissing.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, ch)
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
	if err := d.SetAlertChannel(req.OrgID, req.URL, req.Secret); err != nil {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		return
	}
	ch, _ := d.PublicAlertChannel(req.OrgID)
	writeHTTPJSON(w, http.StatusOK, ch)
}

func (d *Daemon) handleAlertChannelDelete(w http.ResponseWriter, r *http.Request) {
	orgID := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if orgID == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "org_id required")
		return
	}
	if err := d.DeleteAlertChannel(orgID); err != nil {
		writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deleted": orgID})
}
