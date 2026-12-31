package utils

import (
	"crypto/subtle"
	"strings"
)

// BearerTokenMatches reports whether an Authorization header carries key as its
// bearer token, comparing in constant time. An empty key never matches.
func BearerTokenMatches(header, key string) bool {
	token, ok := bearerToken(header)
	return ok && key != "" && subtle.ConstantTimeCompare([]byte(token), []byte(key)) == 1
}

func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	return token, true
}
