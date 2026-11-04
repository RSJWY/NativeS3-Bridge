// Package ping provides the shared liveness probe endpoint: GET /ping answers
// a fixed "pong". External monitors (e.g. uptime kuma) probe it with a keyword
// check, so a 200 from some unrelated process holding the port is not mistaken
// for a healthy bridge. The handler is intentionally stateless and
// dependency-free: it never touches the database, auth stack, or rate limiter,
// so it keeps answering even when every other subsystem is degraded.
package ping

import "net/http"

// Path is the reserved probe path.
const Path = "/ping"

// Body is the fixed response payload matched by keyword monitors.
const Body = "pong"

// Handler serves the probe: GET/HEAD /ping returns 200 with a fixed "pong"
// body. Other methods are rejected so the path cannot be mistaken for a
// generic CORS/health surface.
func Handler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// no-store:拨测结果的 200 不能被中间层缓存,否则探活会滞后于真实故障。
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(Body))
}

// Middleware short-circuits the probe path around a handler chain (auth, rate
// limit, quota, access logging). Every other request — including other methods
// on Path — passes through untouched.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == Path && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			Handler(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
