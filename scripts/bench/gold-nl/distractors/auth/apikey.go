package auth

// allowedKeys lists the API keys the service accepts.
var allowedKeys = map[string]bool{"k-demo": true}

// ValidateAPIKey checks an API key against the allow list.
func ValidateAPIKey(key string) bool {
	if key == "" {
		return false
	}
	return allowedKeys[key]
}
