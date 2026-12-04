package providers

import (
	"net/http"
	"strings"
	"testing"
)

// NID is blocked on purpose: Gemini Web's abuse filter rejects a request that
// carries it with HTTP 503 and a "your computer or network may be sending
// automated queries" page, while the app page and model discovery keep working.
// These tests only use helpers that exist upstream, so they also run on main.

func TestMergeCookieHeadersDropsNID(t *testing.T) {
	got := mergeCookieHeaders("NID=abc; SID=xyz; __Secure-1PSID=psid", "__Secure-1PSID=psid")
	if strings.Contains(got, "NID=") {
		t.Fatalf("NID survived the merge: %q", got)
	}
	for _, want := range []string{"SID=xyz", "__Secure-1PSID=psid"} {
		if !strings.Contains(got, want) {
			t.Fatalf("merged cookies %q missing %q", got, want)
		}
	}
}

func TestApplySetCookiesIgnoresNIDFromResponse(t *testing.T) {
	header := "SID=xyz"
	got, changed := applySetCookies(header, []*http.Cookie{{Name: "NID", Value: "server-issued"}})
	if strings.Contains(got, "NID=") {
		t.Fatalf("server-issued NID was adopted: %q", got)
	}
	if changed {
		t.Fatalf("stripping a blocked cookie reported a change")
	}
}
