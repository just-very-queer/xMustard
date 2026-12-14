package httpapi

import (
	"net/http"
	"strings"

	"example.com/gold/auth"
)

// HandleAccount answers the caller's account page.
func HandleAccount(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s, err := auth.ValidateSession(token)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_, _ = w.Write([]byte(s.UserID))
}
