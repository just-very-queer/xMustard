package httpapi

import "net/http"

// NewMux registers every endpoint on a fresh multiplexer.
func NewMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", HandleHealthCheck)
	mux.HandleFunc("/readyz", HandleReadiness)
	mux.HandleFunc("/account", HandleAccount)
	mux.HandleFunc("/", HandleNotFound)
	return WithPanicRecovery(WithRequestLog(mux))
}
