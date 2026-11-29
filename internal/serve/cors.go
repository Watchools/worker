package serve

import (
	"net/http"
	"strings"
)

const (
	corsAllowMethods  = "GET, HEAD, POST, DELETE"
	corsAllowHeaders  = "Range, Content-Type"
	corsExposeHeaders = "Content-Length, Content-Range, Accept-Ranges"
	corsMaxAge        = "600"
)

// cors lets the web app read the worker's answers from the origins the
// cloud names in its poll answer (web_origins) and the owner's
// WATCHOOLS_WORKER_CORS_ORIGINS. No credentials mode is allowed: the token
// in the path is the only key.
type cors struct {
	// web is read per request, since every poll may change it; nil is none.
	web   func() []string
	extra []string
}

// apply sets the CORS headers before the handler runs, so every answer,
// a 206, a 416 and the mux's own 404 included, carries them. It answers a
// preflight itself and reports whether it did.
func (c cors) apply(w http.ResponseWriter, r *http.Request) bool {
	header := w.Header()
	header.Add("Vary", "Origin")

	origin := r.Header.Get("Origin")
	allowed := origin != "" && c.allows(origin)

	if allowed {
		header.Set("Access-Control-Allow-Origin", origin)
		header.Set("Access-Control-Expose-Headers", corsExposeHeaders)
	}

	if r.Method != http.MethodOptions {
		return false
	}

	if allowed && r.Header.Get("Access-Control-Request-Method") != "" {
		header.Set("Access-Control-Allow-Methods", corsAllowMethods)
		header.Set("Access-Control-Allow-Headers", corsAllowHeaders)
		header.Set("Access-Control-Max-Age", corsMaxAge)
	}

	w.WriteHeader(http.StatusNoContent)

	return true
}

// allows compares origin with each configured one, case and a trailing
// slash aside; the opaque origin "null" is never allowed.
func (c cors) allows(origin string) bool {
	origin = strings.ToLower(origin)
	if origin == "null" {
		return false
	}

	var web []string
	if c.web != nil {
		web = c.web()
	}

	for _, list := range [][]string{
		web,
		c.extra,
	} {
		for _, allowed := range list {
			if strings.TrimSuffix(strings.ToLower(allowed), "/") == origin {
				return true
			}
		}
	}

	return false
}
