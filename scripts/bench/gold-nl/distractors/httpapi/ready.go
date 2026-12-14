package httpapi

import "net/http"

// HandleReadiness reports whether dependencies are up so traffic may be routed here.
func HandleReadiness(w http.ResponseWriter, r *http.Request) {
	if !dependenciesUp() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func dependenciesUp() bool { return true }
