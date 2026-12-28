package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// AlertChannel is an org's notification endpoint for alert-rule
// transitions. Kind "" or "webhook" posts a signed JSON payload to URL
// (the secret signs with X-SmallCloud-Signature-256, HMAC-SHA256, and is
// write-only through the API — GET never returns it). Kind "email" sends
// a plain-text alert through the daemon's configured SMTP relay
// (SMALLCLOUD_SMTP_* env — see smtpConfigFromEnv).
type AlertChannel struct {
	OrgID  string `json:"org_id"`
	Kind   string `json:"kind,omitempty"` // "" | "webhook" | "email"
	URL    string `json:"url,omitempty"`
	Email  string `json:"email,omitempty"`
	Secret string `json:"secret,omitempty"`
}

// IsEmail reports whether the channel delivers via SMTP.
func (c AlertChannel) IsEmail() bool { return c.Kind == "email" }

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

func (s *alertChannelStore) set(orgID string, ch AlertChannel) error {
	if !config.IsValidSlug(orgID) {
		return errors.New("org_id must be a valid lowercase alphanumeric slug")
	}
	ch.OrgID = orgID
	switch ch.Kind {
	case "", "webhook":
		ch.Kind = "webhook"
		u, err := url.Parse(strings.TrimSpace(ch.URL))
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return ErrInvalidChannel
		}
		if err := checkWebhookTarget(u); err != nil {
			return err
		}
		ch.URL = u.String()
		ch.Email = ""
	case "email":
		addr, err := mail.ParseAddress(strings.TrimSpace(ch.Email))
		if err != nil || addr.Address == "" {
			return errors.New("email must be a valid address")
		}
		ch.Email = addr.Address
		ch.URL = ""
		ch.Secret = ""
	default:
		return errors.New("kind must be webhook or email")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels[orgID] = ch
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
		out = append(out, AlertChannel{OrgID: c.OrgID, Kind: c.Kind, URL: c.URL, Email: c.Email})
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
	if ch.IsEmail() {
		d.notifyAlertEmail(ch, rule, appName, value, event)
		return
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

// --- Email channel (SMTP relay) --------------------------------------------
//
// Email delivery is deliberately daemon-scoped: SMTP credentials are
// operator config (env), never tenant data, so a scoped org token cannot
// aim mail through arbitrary relays. Per-org channels only choose the
// recipient address.
//
// Env:
//   SMALLCLOUD_SMTP_ADDR           host:port (required, e.g. smtp.example.com:587)
//   SMALLCLOUD_SMTP_USER           SMTP auth user (optional for open relays)
//   SMALLCLOUD_SMTP_PASSWORD       auth password (or _FILE variant)
//   SMALLCLOUD_SMTP_FROM           From address (default: user, else smallcloud@localhost)
//   SMALLCLOUD_SMTP_TLS            "starttls" (default) or "tls" (implicit TLS, e.g. :465)

type smtpConfig struct {
	addr     string
	user     string
	pass     string
	from     string
	implicit bool
}

func smtpConfigFromEnv() (*smtpConfig, error) {
	addr := strings.TrimSpace(os.Getenv("SMALLCLOUD_SMTP_ADDR"))
	if addr == "" {
		return nil, errors.New("SMALLCLOUD_SMTP_ADDR not set")
	}
	pass := os.Getenv("SMALLCLOUD_SMTP_PASSWORD")
	if pass == "" {
		if f := strings.TrimSpace(os.Getenv("SMALLCLOUD_SMTP_PASSWORD_FILE")); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("read SMALLCLOUD_SMTP_PASSWORD_FILE: %w", err)
			}
			pass = strings.TrimSpace(string(b))
		}
	}
	from := strings.TrimSpace(os.Getenv("SMALLCLOUD_SMTP_FROM"))
	user := strings.TrimSpace(os.Getenv("SMALLCLOUD_SMTP_USER"))
	if from == "" {
		from = user
	}
	if from == "" {
		from = "smallcloud@localhost"
	}
	if _, err := mail.ParseAddress(from); err != nil {
		return nil, fmt.Errorf("SMALLCLOUD_SMTP_FROM is not a valid address: %w", err)
	}
	return &smtpConfig{
		addr:     addr,
		user:     user,
		pass:     pass,
		from:     from,
		implicit: strings.EqualFold(strings.TrimSpace(os.Getenv("SMALLCLOUD_SMTP_TLS")), "tls"),
	}, nil
}

// notifyAlertEmail delivers one alert transition over SMTP in a goroutine;
// failures are audited exactly like webhook delivery failures.
func (d *Daemon) notifyAlertEmail(ch AlertChannel, rule AlertRule, appName string, value float64, event string) {
	cfg, err := smtpConfigFromEnv()
	if err != nil {
		d.audit.Record(AuditEvent{
			Type:    "alert_notify_failed",
			OrgID:   rule.OrgID,
			AppName: appName,
			Detail:  fmt.Sprintf("rule=%s event=%s: %v", rule.ID, event, err),
		})
		return
	}
	go func() {
		subject := fmt.Sprintf("[smallcloud] %s: %s/%s rule %s", event, rule.OrgID, appName, rule.ID)
		body := fmt.Sprintf("smallcloud alert notification\n\n"+
			"event:     %s\norg:       %s\napp:       %s\nrule:      %s\n"+
			"metric:    %s\nop:        %s\nthreshold: %.2f\nvalue:     %.4f\nseverity:  %s\ntime:      %s\n",
			event, rule.OrgID, appName, rule.ID, rule.Metric, rule.Op,
			rule.Threshold, value, rule.Severity, time.Now().UTC().Format(time.RFC3339))
		if err := sendAlertEmail(cfg, ch.Email, subject, body); err != nil {
			d.audit.Record(AuditEvent{
				Type:    "alert_notify_failed",
				OrgID:   rule.OrgID,
				AppName: appName,
				Detail:  fmt.Sprintf("rule=%s event=%s email: %v", rule.ID, event, err),
			})
		}
	}()
}

// sendAlertEmail transmits one message. Fields are single-line slugs by
// contract; CR/LF are stripped defensively against header injection.
func sendAlertEmail(cfg *smtpConfig, to, subject, body string) error {
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' {
				return ' '
			}
			return r
		}, s)
	}
	msg := "From: " + clean(cfg.from) + "\r\n" +
		"To: " + clean(to) + "\r\n" +
		"Subject: " + clean(subject) + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" + body

	var auth smtp.Auth
	if cfg.user != "" {
		host, _, err := net.SplitHostPort(cfg.addr)
		if err != nil {
			return err
		}
		auth = smtp.PlainAuth("", cfg.user, cfg.pass, host)
	}
	if cfg.implicit {
		return sendAlertEmailTLS(cfg, auth, to, msg)
	}
	return smtp.SendMail(cfg.addr, auth, cfg.from, []string{to}, []byte(msg))
}

// sendAlertEmailTLS is the implicit-TLS path (SMALLCLOUD_SMTP_TLS=tls,
// typical for port 465) — smtp.SendMail only does STARTTLS.
func sendAlertEmailTLS(cfg *smtpConfig, auth smtp.Auth, to, msg string) error {
	host, _, err := net.SplitHostPort(cfg.addr)
	if err != nil {
		return err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", cfg.addr, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	if err != nil {
		return err
	}
	defer conn.Close()
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if auth != nil {
		if ok, _ := client.Extension("AUTH"); ok {
			if err := client.Auth(auth); err != nil {
				return err
			}
		}
	}
	if err := client.Mail(cfg.from); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return client.Quit()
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
	return AlertChannel{OrgID: c.OrgID, Kind: c.Kind, URL: c.URL, Email: c.Email}, true
}

// SetAlertChannel stores the org's alert channel (webhook or email). An
// empty secret retains the previously configured webhook secret; secrets
// are meaningless for email channels and are dropped.
func (d *Daemon) SetAlertChannel(orgID string, in AlertChannel) error {
	if in.Kind == "email" {
		if _, err := smtpConfigFromEnv(); err != nil {
			return fmt.Errorf("email channels require SMTP configuration: %w", err)
		}
	}
	if in.Secret == "" {
		if prev, ok := d.alertChannels.get(orgID); ok && !prev.IsEmail() {
			in.Secret = prev.Secret
		}
	}
	if err := d.alertChannels.set(orgID, in); err != nil {
		return err
	}
	d.persistNow()
	stored, _ := d.alertChannels.get(orgID)
	detail := "kind=" + stored.Kind
	if stored.IsEmail() {
		detail += " email=" + stored.Email
	} else {
		detail += " url=" + auditSafeURL(stored.URL)
	}
	d.audit.Record(AuditEvent{Type: "alert_channel_set", OrgID: orgID, Detail: detail})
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
		Kind   string `json:"kind"`
		URL    string `json:"url"`
		Email  string `json:"email"`
		Secret string `json:"secret"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := d.SetAlertChannel(req.OrgID, AlertChannel{
		Kind: req.Kind, URL: req.URL, Email: req.Email, Secret: req.Secret,
	}); err != nil {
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
