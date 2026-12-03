package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// accessLogSource tails per-site Caddy JSON access logs and reports
// request/egress counter deltas (EXP-G2). Each site block renders
// `log { output file <dir>/<domain>.access.log format json }`.
//
// First sight of a file seeks to END — history is never metered, so a
// daemon restart can't re-bill existing logs. Files created during
// runtime lose up to one tick of lines before first sight: bounded
// undercount over the risk of double-counting.
type accessLogSource struct {
	dir     string
	maxRead int64 // per-file per-sample byte cap

	mu      sync.Mutex
	offsets map[string]int64
}

func newAccessLogSource(dir string) *accessLogSource {
	return &accessLogSource{dir: dir, maxRead: 4 << 20, offsets: make(map[string]int64)}
}

// caddyAccessEntry is the subset of Caddy's JSON access-log record used here.
type caddyAccessEntry struct {
	Size    int64 `json:"size"`
	Status  int   `json:"status"`
	Request struct {
		Host string `json:"host"`
	} `json:"request"`
}

func (s *accessLogSource) Sample(_ context.Context, routes []RouteEntry) []UsageDelta {
	byDomain := make(map[string]tenantRef, len(routes))
	for _, r := range routes {
		if r.Domain != "" {
			byDomain[strings.ToLower(r.Domain)] = tenantRef{org: r.OrgID, app: r.AppName}
		}
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil // dir absent/unreadable → no signal, not an error
	}
	agg := make(map[string]*UsageDelta)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".access.log") {
			continue
		}
		s.scanFile(filepath.Join(s.dir, name), byDomain, agg)
	}
	out := make([]UsageDelta, 0, len(agg))
	for _, d := range agg {
		out = append(out, *d)
	}
	return out
}

type tenantRef struct{ org, app string }

func (s *accessLogSource) scanFile(path string, byDomain map[string]tenantRef, agg map[string]*UsageDelta) {
	s.mu.Lock()
	off, seen := s.offsets[path]
	f, err := os.Open(path)
	if err != nil {
		s.mu.Unlock()
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		s.mu.Unlock()
		return
	}
	switch {
	case !seen:
		off = st.Size() // first sight → skip history
	case st.Size() < off:
		off = 0 // truncated/rotated → restart at 0
	}
	if st.Size() > off {
		end := st.Size()
		if end-off > s.maxRead {
			off = end - s.maxRead // drop the oldest overflow, keep the tail
		}
		if _, err := f.Seek(off, 0); err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
			var lastNL int64 = off
			for sc.Scan() {
				line := sc.Bytes()
				lastNL += int64(len(line)) + 1
				var rec caddyAccessEntry
				if json.Unmarshal(line, &rec) != nil {
					continue
				}
				host := strings.ToLower(strings.TrimSpace(rec.Request.Host))
				if i := strings.IndexByte(host, ':'); i >= 0 {
					host = host[:i]
				}
				tk, ok := byDomain[host]
				if !ok {
					continue
				}
				key := tenantKey(tk.org, tk.app)
				d, ok := agg[key]
				if !ok {
					d = &UsageDelta{OrgID: tk.org, AppName: tk.app}
					agg[key] = d
				}
				d.Requests++
				d.BytesOut += rec.Size
				if rec.Status >= 500 {
					d.Errors++
				}
			}
			if err := sc.Err(); err != nil {
				// A line beyond the scanner cap (or a read error) ends
				// the scan — keeping lastNL would retry the same
				// oversized line on every tick and stall metering.
				off = st.Size()
			} else {
				off = lastNL
			}
			if off > st.Size() {
				off = st.Size()
			}
		}
	}
	s.offsets[path] = off
	s.mu.Unlock()
}
