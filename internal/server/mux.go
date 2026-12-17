package server

import "net/http"

// MuxOption configures optional routes of NewMux.
type MuxOption func(*muxConfig)

type muxConfig struct{ enrollKey string }

// WithEnrollKey enables POST /v1/enroll (ScrewLogger-Setup.exe self-enrollment)
// for requests carrying this install key. Empty leaves it disabled.
func WithEnrollKey(key string) MuxOption { return func(c *muxConfig) { c.enrollKey = key } }

// NewMux assembles every HTTP route (ingest, health, query API, admin, agent
// auto-update, and self-enrollment). rel may be nil, in which case the
// auto-update endpoints return 404; without WithEnrollKey, so does enrollment.
func NewMux(store *Store, auth *AdminAuth, rel *AgentRelease, opts ...MuxOption) http.Handler {
	var cfg muxConfig
	for _, o := range opts {
		o(&cfg)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/enroll", EnrollHandler(store, cfg.enrollKey))
	mux.Handle("POST /v1/ingest", IngestHandler(store))
	mux.Handle("POST /v1/ingest/shares", ShareIngestHandler(store))
	mux.HandleFunc("GET /v1/designers", DeviceDesignersList(store))
	mux.HandleFunc("POST /v1/designers", DeviceDesignerRegister(store))
	mux.HandleFunc("GET /v1/agent/version", AgentVersionHandler(store, rel))
	mux.HandleFunc("GET /v1/agent/download", AgentDownloadHandler(store, rel))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.Handle("/api/v1/", QueryAPI(store))
	mux.HandleFunc("POST /admin/login", auth.Login)
	mux.HandleFunc("POST /admin/logout", auth.Logout)
	mux.Handle("/admin/api/", AdminAPI(store, auth))
	mux.Handle("/admin/", Dashboard())
	return mux
}
