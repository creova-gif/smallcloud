package cp

import (
	"embed"
	"net/http"
)

//go:embed console/index.html
var consoleFS embed.FS

// handleConsole serves the hosted console (CP-4) — a single-file static
// app on the Paper botanical design system that talks to the
// account-authed /v1 surfaces.
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	b, err := consoleFS.ReadFile("console/index.html")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "console missing")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// handleListOrgs returns the caller's orgs — the console's overview feed.
func (s *Server) handleListOrgs(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	s.store.mu.Lock()
	out := make([]Org, 0, len(s.store.Orgs))
	for _, o := range s.store.Orgs {
		if o.AccountID == acct.ID {
			out = append(out, o)
		}
	}
	s.store.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"orgs": out})
}
