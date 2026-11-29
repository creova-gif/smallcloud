package cp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxTaskBody    = 1 << 20
	defaultPollMs  = 25000
	defaultRelayMs = 60000
)

// Server is the control-plane HTTP surface.
type Server struct {
	store *Store
}

func NewServer(store *Store) *Server { return &Server{store: store} }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// Handler mounts the CP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/accounts", s.handleCreateAccount)
	mux.HandleFunc("POST /v1/orgs", s.handleCreateOrg)
	mux.HandleFunc("POST /v1/links", s.handleCreateLink)
	mux.HandleFunc("POST /v1/daemons/register", s.handleRegisterDaemon)
	mux.HandleFunc("GET /v1/daemons", s.handleListDaemons)
	mux.HandleFunc("GET /v1/tunnel/poll", s.handleTunnelPoll)
	mux.HandleFunc("POST /v1/tunnel/respond", s.handleTunnelRespond)
	// Relay: any CP client request forwarded to a linked daemon over the
	// tunnel. Path is /v1/relay/{daemonID}/<daemon path>.
	mux.HandleFunc("/v1/relay/", s.handleRelay)
	return mux
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Email) == "" {
		writeErr(w, http.StatusBadRequest, "email required")
		return
	}
	writeJSON(w, http.StatusOK, s.store.CreateAccount(strings.TrimSpace(req.Email)))
}

func (s *Server) handleCreateOrg(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"account_id"`
		Name      string `json:"name"`
		Compute   string `json:"compute"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "name required")
		return
	}
	org, err := s.store.CreateOrg(req.AccountID, strings.TrimSpace(req.Name), req.Compute)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, org)
}

func (s *Server) handleCreateLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrgID string `json:"org_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	link, err := s.store.CreateLink(req.OrgID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, link)
}

func (s *Server) handleRegisterDaemon(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code  string `json:"code"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "code required")
		return
	}
	d, secret, err := s.store.RegisterDaemon(req.Code, req.Label)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"daemon": d,
		"secret": secret, // shown once — daemon stores it
	})
}

func (s *Server) handleListDaemons(w http.ResponseWriter, _ *http.Request) {
	out := make([]LinkedDaemon, 0, len(s.store.Daemons))
	for _, d := range s.store.Daemons {
		out = append(out, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"daemons": out})
}

// daemonAuth authenticates tunnel-side requests: Authorization: Bearer
// <daemonID>:<secret>.
func (s *Server) daemonAuth(r *http.Request) (*LinkedDaemon, error) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, secret, ok := strings.Cut(auth, ":")
	if !ok || id == "" || secret == "" {
		return nil, ErrDaemonMissing
	}
	return s.store.Authenticate(id, secret)
}

func (s *Server) handleTunnelPoll(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	wait := time.Duration(defaultPollMs) * time.Millisecond
	if wms := r.URL.Query().Get("wait_ms"); wms != "" {
		var ms int
		if _, err := fmt.Sscanf(wms, "%d", &ms); err == nil && ms > 0 && ms <= 30000 {
			wait = time.Duration(ms) * time.Millisecond
		}
	}
	task := s.store.PollCtx(r.Context(), d.ID, wait)
	if task == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) handleTunnelRespond(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var res TunnelResult
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody*2)).Decode(&res); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.Resolve(d.ID, res); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "delivered"})
}

// handleRelay forwards a CP-side request to a linked daemon over the
// tunnel and writes the daemon's response back.
func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	// /v1/relay/{daemonID}/<daemon path>
	rest := strings.TrimPrefix(r.URL.Path, "/v1/relay/")
	daemonID, daemonPath, _ := strings.Cut(rest, "/")
	if daemonID == "" {
		writeErr(w, http.StatusBadRequest, "daemon id required")
		return
	}
	daemonPath = "/" + daemonPath
	if q := r.URL.RawQuery; q != "" {
		daemonPath += "?" + q
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxTaskBody))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	task := TunnelTask{
		ID:      newID("task"),
		Method:  r.Method,
		Path:    daemonPath,
		Headers: map[string]string{"Content-Type": r.Header.Get("Content-Type")},
		Body:    body,
	}
	ch, err := s.store.Enqueue(daemonID, task)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	select {
	case res := <-ch:
		if res.Error != "" {
			writeErr(w, http.StatusBadGateway, res.Error)
			return
		}
		for k, v := range res.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.Status)
		_, _ = w.Write(res.Body)
	case <-time.After(time.Duration(defaultRelayMs) * time.Millisecond):
		writeErr(w, http.StatusGatewayTimeout, ErrTaskTimeout.Error())
	case <-r.Context().Done():
		return
	}
}
