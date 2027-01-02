package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/configs"
	"gemini-web-to-api/internal/modules/providers"
	"gemini-web-to-api/internal/server"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

const (
	testAPIKey  = "test-admin-key"
	testPSID    = "current-psid-value"
	testPSIDTS  = "current-ts-value"
	adminPath   = "/admin/cookies"
	jsonHeaders = "application/json"
)

type testHarness struct {
	app       *fiber.App
	client    *providers.Client
	apiKey    string
	checkHits int
}

// errRejected mimics the error Init returns when Google refuses the session.
var errRejected = errors.New("authentication failed: SNlM0e not found")

// newHarness builds the app with the real controller and a provider client
// whose Google session check is faked, so tests never touch the network.
func newHarness(t *testing.T, apiKey string, check func(ctx context.Context, header string) error) *testHarness {
	t.Helper()
	t.Chdir(t.TempDir())

	h := &testHarness{apiKey: apiKey}

	cfg := &configs.Config{Gemini: configs.GeminiConfig{
		Cookies:         "NID=extra; __Secure-1PSID=" + testPSID + "; __Secure-1PSIDTS=" + testPSIDTS,
		Secure1PSID:     testPSID,
		Secure1PSIDTS:   testPSIDTS,
		CookieAPIKey:    apiKey,
		RefreshInterval: 60,
		MaxRetries:      1,
	}}

	h.client = providers.NewClientWithSessionValidator(cfg, zap.NewNop(), func(ctx context.Context, header string) error {
		h.checkHits++
		if check != nil {
			return check(ctx, header)
		}
		return nil
	})

	app := fiber.New()
	NewController(h.client, cfg, zap.NewNop()).Register(app)
	server.Register404Handler(app)
	h.app = app
	return h
}

func (h *testHarness) do(t *testing.T, method, path, body string, auth bool) (int, []byte) {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", jsonHeaders)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+h.apiKey)
	}

	resp, err := h.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, payload
}

func updateBody(header string) string {
	raw, err := json.Marshal(map[string]string{"cookies": header})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func TestAdminRoutesAbsentWithoutAPIKey(t *testing.T) {
	h := newHarness(t, "", nil)

	for _, method := range []string{http.MethodPost, http.MethodGet} {
		status, _ := h.do(t, method, adminPath, updateBody("__Secure-1PSID=x; __Secure-1PSIDTS=y"), true)
		if status != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404 when GEMINI_COOKIE_API_KEY is unset", method, adminPath, status)
		}
	}
	if h.checkHits != 0 {
		t.Fatalf("session checks = %d, want 0", h.checkHits)
	}
}

func TestAdminRoutesRejectBadToken(t *testing.T) {
	h := newHarness(t, testAPIKey, nil)

	cases := []struct {
		name   string
		header string
	}{
		{name: "missing"},
		{name: "wrong token", header: "Bearer wrong-key"},
		{name: "wrong scheme", header: "Basic " + testAPIKey},
		{name: "empty token", header: "Bearer "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, adminPath, strings.NewReader(updateBody("__Secure-1PSID=x; __Secure-1PSIDTS=y")))
			req.Header.Set("Content-Type", jsonHeaders)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			resp, err := h.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}

			status, _ := h.do(t, http.MethodGet, adminPath, "", false)
			if status != http.StatusUnauthorized {
				t.Fatalf("GET without token = %d, want 401", status)
			}
		})
	}

	if h.checkHits != 0 {
		t.Fatalf("session checks = %d, want 0", h.checkHits)
	}
}

func TestAdminRejectsMalformedBody(t *testing.T) {
	h := newHarness(t, testAPIKey, nil)

	status, body := h.do(t, http.MethodPost, adminPath, `{"cookies":`, true)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", status, body)
	}
	if !strings.Contains(string(body), "error") {
		t.Fatalf("body = %s, want an error field", body)
	}
	if h.checkHits != 0 {
		t.Fatalf("session checks = %d, want 0", h.checkHits)
	}
}

func TestAdminRejectsMissingRequiredCookiesAndKeepsSession(t *testing.T) {
	h := newHarness(t, testAPIKey, nil)

	_, before := h.do(t, http.MethodGet, adminPath, "", true)

	status, body := h.do(t, http.MethodPost, adminPath, updateBody("NID=extra; __Secure-1PSIDTS=fresh-ts"), true)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", status, body)
	}
	if !strings.Contains(string(body), "__Secure-1PSID") {
		t.Fatalf("body = %s, want the missing cookie named", body)
	}

	status, body = h.do(t, http.MethodPost, adminPath, updateBody("NID=extra; __Secure-1PSID=fresh-psid"), true)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", status, body)
	}
	if !strings.Contains(string(body), "__Secure-1PSIDTS") {
		t.Fatalf("body = %s, want the missing cookie named", body)
	}

	if h.client.GetCookies().Secure1PSID != testPSID || h.client.GetCookies().Secure1PSIDTS != testPSIDTS {
		t.Fatalf("session = %+v, want the original pair untouched", h.client.GetCookies())
	}
	if h.checkHits != 0 {
		t.Fatalf("session checks = %d, want 0", h.checkHits)
	}

	_, after := h.do(t, http.MethodGet, adminPath, "", true)
	if fingerprintOf(before) != fingerprintOf(after) {
		t.Fatalf("fingerprint changed: %s -> %s", fingerprintOf(before), fingerprintOf(after))
	}
}

func TestAdminSamePSIDTSIsNoopWithoutGoogleCall(t *testing.T) {
	h := newHarness(t, testAPIKey, nil)

	// A first push makes the session live and healthy (one session check).
	const newTS = "pushed-ts-value"
	if status, body := h.do(t, http.MethodPost, adminPath,
		updateBody("NID=extra; __Secure-1PSID="+testPSID+"; __Secure-1PSIDTS="+newTS), true); status != http.StatusOK {
		t.Fatalf("first push: status = %d, want 200 (body %s)", status, body)
	}

	status, body := h.do(t, http.MethodPost, adminPath,
		updateBody("NID=rotated; __Secure-1PSID="+testPSID+"; __Secure-1PSIDTS="+newTS), true)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	if got := decodeMap(t, body)["status"]; got != string(providers.CookieUpdateNoop) {
		t.Fatalf("status field = %v, want %q", got, providers.CookieUpdateNoop)
	}
	if h.checkHits != 1 {
		t.Fatalf("session checks = %d, want 1: none for the same-PSIDTS push", h.checkHits)
	}
	if cookies := h.client.GetCookies(); cookies.Secure1PSIDTS != newTS {
		t.Fatalf("psidts = %q, want unchanged", cookies.Secure1PSIDTS)
	}
}

func TestAdminHappyPathSwapsAndPersistsSession(t *testing.T) {
	var checked string
	h := newHarness(t, testAPIKey, func(_ context.Context, header string) error {
		checked = header
		return nil
	})

	const newPSID = "fresh-psid-value"
	const newPSIDTS = "fresh-ts-value"
	header := "NID=extra; __Secure-1PSID=" + newPSID + "; __Secure-1PSIDTS=" + newPSIDTS

	status, body := h.do(t, http.MethodPost, adminPath, updateBody(header), true)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	payload := decodeMap(t, body)
	if payload["status"] != string(providers.CookieUpdateApplied) {
		t.Fatalf("status field = %v, want %q", payload["status"], providers.CookieUpdateApplied)
	}
	if payload["source"] != providers.CookieSourceAdminAPI {
		t.Fatalf("source field = %v, want %q", payload["source"], providers.CookieSourceAdminAPI)
	}
	if checked != header {
		t.Fatalf("session check header = %q, want the pushed header", checked)
	}
	if h.checkHits != 1 {
		t.Fatalf("session checks = %d, want 1", h.checkHits)
	}

	cookies := h.client.GetCookies()
	if cookies.Secure1PSID != newPSID || cookies.Secure1PSIDTS != newPSIDTS {
		t.Fatalf("session = %+v, want the pushed pair", cookies)
	}

	hash := sha256.Sum256([]byte(newPSID))
	cachePath := filepath.Join(".cookies", hex.EncodeToString(hash[:])+".txt")
	persisted, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("reading cookie cache: %v", err)
	}
	if string(persisted) != newPSIDTS {
		t.Fatalf("cache = %q, want %q", string(persisted), newPSIDTS)
	}

	status, body = h.do(t, http.MethodGet, adminPath, "", true)
	if status != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body %s)", status, body)
	}
	if strings.Contains(string(body), newPSID) || strings.Contains(string(body), newPSIDTS) {
		t.Fatalf("GET body leaks cookie material: %s", body)
	}
}

func TestAdminRejectedCookiesLeaveSessionUntouched(t *testing.T) {
	h := newHarness(t, testAPIKey, func(context.Context, string) error {
		return errRejected
	})

	_, before := h.do(t, http.MethodGet, adminPath, "", true)

	status, body := h.do(t, http.MethodPost, adminPath,
		updateBody("__Secure-1PSID=bad-psid; __Secure-1PSIDTS=bad-ts"), true)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", status, body)
	}
	if strings.Contains(string(body), "bad-psid") || strings.Contains(string(body), "bad-ts") {
		t.Fatalf("error body leaks cookie material: %s", body)
	}

	_, after := h.do(t, http.MethodGet, adminPath, "", true)
	if fingerprintOf(before) != fingerprintOf(after) {
		t.Fatalf("fingerprint changed after a rejected update")
	}
	if cookies := h.client.GetCookies(); cookies.Secure1PSIDTS != testPSIDTS {
		t.Fatalf("psidts = %q, want untouched", cookies.Secure1PSIDTS)
	}
}

func TestAdminStatusReturnsRedactedFingerprint(t *testing.T) {
	h := newHarness(t, testAPIKey, nil)

	status, body := h.do(t, http.MethodGet, adminPath, "", true)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}

	payload := decodeMap(t, body)
	fingerprint, _ := payload["psid_fingerprint"].(string)
	sum := sha256.Sum256([]byte(testPSID))
	want := hex.EncodeToString(sum[:])[:12]
	if fingerprint != want {
		t.Fatalf("psid_fingerprint = %q, want %q", fingerprint, want)
	}

	age, ok := payload["cache_age_seconds"].(float64)
	if !ok || age < 0 {
		t.Fatalf("cache_age_seconds = %v, want a non-negative number", payload["cache_age_seconds"])
	}
	updatedAt, _ := payload["updated_at"].(string)
	if _, err := time.Parse(time.RFC3339, updatedAt); err != nil {
		t.Fatalf("updated_at = %q, want RFC3339: %v", updatedAt, err)
	}
	if payload["source"] != providers.CookieSourceEnv {
		t.Fatalf("source = %v, want %q", payload["source"], providers.CookieSourceEnv)
	}
	if _, ok := payload["auth_user"].(string); !ok {
		t.Fatalf("auth_user = %v, want string field", payload["auth_user"])
	}
	if _, ok := payload["account_id"].(string); !ok {
		t.Fatalf("account_id = %v, want string field", payload["account_id"])
	}
	if _, ok := payload["account_email"].(string); !ok {
		t.Fatalf("account_email = %v, want string field", payload["account_email"])
	}
	if strings.Contains(string(body), testPSID) || strings.Contains(string(body), testPSIDTS) {
		t.Fatalf("status body leaks cookie material: %s", body)
	}
}

func TestAdminAuthUserSwapAndValidation(t *testing.T) {
	h := newHarness(t, testAPIKey, nil)
	header := "__Secure-1PSID=" + testPSID + "; __Secure-1PSIDTS=" + testPSIDTS

	badBody, _ := json.Marshal(map[string]string{"cookies": header, "auth_user": "invalid"})
	if status, body := h.do(t, http.MethodPost, adminPath, string(badBody), true); status != http.StatusBadRequest {
		t.Fatalf("invalid auth_user: status = %d, want 400 (body %s)", status, body)
	}

	reqBody, _ := json.Marshal(map[string]string{"cookies": header, "auth_user": "1"})
	status, body := h.do(t, http.MethodPost, adminPath, string(reqBody), true)
	if status != http.StatusOK {
		t.Fatalf("POST auth_user=1: status = %d, want 200 (body %s)", status, body)
	}
	if got := decodeMap(t, body)["auth_user"]; got != "1" {
		t.Fatalf("POST auth_user = %v, want \"1\"", got)
	}

	status, body = h.do(t, http.MethodGet, adminPath, "", true)
	if status != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body %s)", status, body)
	}
	if got := decodeMap(t, body)["auth_user"]; got != "1" {
		t.Fatalf("GET auth_user = %v, want \"1\"", got)
	}

	// Same session + same auth_user is a noop.
	status, body = h.do(t, http.MethodPost, adminPath, string(reqBody), true)
	if status != http.StatusOK {
		t.Fatalf("second POST: status = %d, want 200 (body %s)", status, body)
	}
	if got := decodeMap(t, body)["status"]; got != string(providers.CookieUpdateNoop) {
		t.Fatalf("second POST status = %v, want %q", got, providers.CookieUpdateNoop)
	}
	if h.checkHits != 1 {
		t.Fatalf("session checks = %d, want 1", h.checkHits)
	}
}

func TestAdminCheckEndpointAuthAndDisabled(t *testing.T) {
	disabled := newHarness(t, "", nil)
	status, _ := disabled.do(t, http.MethodPost, adminPath+"/check", "", true)
	if status != http.StatusNotFound {
		t.Fatalf("POST /admin/cookies/check when disabled = %d, want 404", status)
	}

	h := newHarness(t, testAPIKey, nil)
	status, _ = h.do(t, http.MethodPost, adminPath+"/check", "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("POST /admin/cookies/check without token = %d, want 401", status)
	}
	if h.checkHits != 0 {
		t.Fatalf("session checks = %d, want 0", h.checkHits)
	}
}

func TestAdminCheckSessionHealthyExpiredAndNetworkError(t *testing.T) {
	var checkErr error
	h := newHarness(t, testAPIKey, func(_ context.Context, _ string) error {
		return checkErr
	})

	// 1. Healthy check returns 200 with healthy=true, psidts_fingerprint, and last_checked_at.
	status, body := h.do(t, http.MethodPost, adminPath+"/check", "", true)
	if status != http.StatusOK {
		t.Fatalf("healthy check status = %d, want 200 (body %s)", status, body)
	}
	got := decodeMap(t, body)
	if got["healthy"] != true {
		t.Fatalf("healthy = %v, want true", got["healthy"])
	}
	sum := sha256.Sum256([]byte(testPSIDTS))
	wantTS := hex.EncodeToString(sum[:])[:12]
	if got["psidts_fingerprint"] != wantTS {
		t.Fatalf("psidts_fingerprint = %v, want %q", got["psidts_fingerprint"], wantTS)
	}
	if got["last_error"] != "" {
		t.Fatalf("last_error = %v, want empty", got["last_error"])
	}
	if got["last_checked_at"] == "" {
		t.Fatalf("last_checked_at is empty, want RFC3339 timestamp")
	}

	// 2. Transient network failure returns 502 and preserves healthy=true.
	checkErr = errors.New("failed to reach gemini app: dial timeout")
	status, body = h.do(t, http.MethodPost, adminPath+"/check", "", true)
	if status != http.StatusBadGateway {
		t.Fatalf("network error check status = %d, want 502 (body %s)", status, body)
	}
	_, getBody := h.do(t, http.MethodGet, adminPath, "", true)
	if decodeMap(t, getBody)["healthy"] != true {
		t.Fatalf("GET healthy after transient error = %v, want true", decodeMap(t, getBody)["healthy"])
	}

	// 3. Google rejection marks session unhealthy (200 with healthy=false + sanitized last_error).
	checkErr = errRejected
	status, body = h.do(t, http.MethodPost, adminPath+"/check", "", true)
	if status != http.StatusOK {
		t.Fatalf("expired check status = %d, want 200 (body %s)", status, body)
	}
	got = decodeMap(t, body)
	if got["healthy"] != false {
		t.Fatalf("healthy = %v, want false", got["healthy"])
	}
	if got["last_error"] != "cookies rejected by Google" {
		t.Fatalf("last_error = %v, want %q", got["last_error"], "cookies rejected by Google")
	}

	// GET /admin/cookies reflects unhealthy state without calling Google again.
	hitsBeforeGet := h.checkHits
	status, getBody = h.do(t, http.MethodGet, adminPath, "", true)
	if status != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", status)
	}
	if decodeMap(t, getBody)["healthy"] != false {
		t.Fatalf("GET healthy = %v, want false", decodeMap(t, getBody)["healthy"])
	}
	if h.checkHits != hitsBeforeGet {
		t.Fatalf("GET triggered a Google check (%d -> %d)", hitsBeforeGet, h.checkHits)
	}
}

func TestAdminCheckEndpointIsRateLimited(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := &configs.Config{
		Gemini: configs.GeminiConfig{
			Cookies:         "NID=extra; __Secure-1PSID=" + testPSID + "; __Secure-1PSIDTS=" + testPSIDTS,
			Secure1PSID:     testPSID,
			Secure1PSIDTS:   testPSIDTS,
			CookieAPIKey:    testAPIKey,
			RefreshInterval: 60,
			MaxRetries:      1,
		},
		RateLimit: configs.RateLimitConfig{
			Enabled:     true,
			MaxRequests: 1,
			WindowMs:    60_000,
		},
	}

	client := providers.NewClientWithSessionValidator(cfg, zap.NewNop(), func(context.Context, string) error {
		return nil
	})
	app := server.NewGeminiWebToAPI(zap.NewNop(), cfg)
	NewController(client, cfg, zap.NewNop()).Register(app)

	doReq := func(method, path string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// Authenticated GET /admin/cookies remains exempt from rate limiting.
	for i := 0; i < 3; i++ {
		if code := doReq(http.MethodGet, adminPath); code != http.StatusOK {
			t.Fatalf("GET #%d = %d, want 200 (exempt)", i+1, code)
		}
	}

	// POST /admin/cookies/check is subject to the global rate limiter.
	if code := doReq(http.MethodPost, adminPath+"/check"); code != http.StatusOK {
		t.Fatalf("first POST /check = %d, want 200", code)
	}
	if code := doReq(http.MethodPost, adminPath+"/check"); code != http.StatusTooManyRequests {
		t.Fatalf("second POST /check = %d, want 429", code)
	}
}

func decodeMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(body), &out); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	return out
}

func fingerprintOf(body []byte) string {
	var out struct {
		Fingerprint string `json:"psid_fingerprint"`
	}
	_ = json.Unmarshal(body, &out)
	return out.Fingerprint
}
