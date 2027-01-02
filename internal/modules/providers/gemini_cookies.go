package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/imroc/req/v3"
	"go.uber.org/zap"
)

// Sources recorded on CookieStore.Source. They describe where the cookies in
// use came from and never contain secret material.
const (
	CookieSourceEnv      = "env"
	CookieSourceRotation = "rotation"
	CookieSourceAdminAPI = "admin-api"
)

// cookieFingerprintLen is the number of hex characters of the __Secure-1PSID
// SHA-256 exposed by the status endpoint. It is long enough to correlate
// deployments and too short to recover the cookie.
const cookieFingerprintLen = 12

// CookieUpdateStatus describes the outcome of UpdateCookies.
type CookieUpdateStatus string

const (
	// CookieUpdateApplied means the pushed cookies passed validation and are
	// now in use.
	CookieUpdateApplied CookieUpdateStatus = "updated"
	// CookieUpdateNoop means the pushed __Secure-1PSIDTS is already in use, so
	// nothing was validated or changed.
	CookieUpdateNoop CookieUpdateStatus = "noop"
)

// CookieUpdateResult reports what UpdateCookies did.
type CookieUpdateResult struct {
	Status            CookieUpdateStatus
	UpdatedAt         time.Time
	Source            string
	AuthUser          string
	AccountID         string
	AccountEmail      string
	PSIDTSFingerprint string
	Healthy           bool
	LastError         string
	LastCheckedAt     time.Time
}

// CookieValidationError reports a pushed cookie set that was rejected. The
// reason is short and contains no cookie material.
type CookieValidationError struct {
	Reason string
}

func (e *CookieValidationError) Error() string { return e.Reason }

// CookieSessionCheckError reports that the pushed cookies could not be
// verified against Google (network failure or an unusable response). It means
// "try again later", not "these cookies are bad".
type CookieSessionCheckError struct {
	Err error
}

func (e *CookieSessionCheckError) Error() string {
	if e.Err == nil {
		return "session check failed"
	}
	return fmt.Sprintf("session check failed: %v", e.Err)
}

func (e *CookieSessionCheckError) Unwrap() error { return e.Err }

// CookieStatus is the redacted view of the live session served by the status
// endpoint. It never carries __Secure-1PSID or __Secure-1PSIDTS.
type CookieStatus struct {
	// Fingerprint is the first cookieFingerprintLen hex characters of the
	// SHA-256 of __Secure-1PSID.
	Fingerprint string
	// CacheAge is how long ago the in-use set was last updated. Every update
	// rewrites the on-disk cache, so this is also the age of the cache entry.
	CacheAge time.Duration
	// UpdatedAt is when the in-use set was last updated.
	UpdatedAt time.Time
	// Source is the origin of the in-use set (env, rotation, admin-api).
	Source string
	// AuthUser is the normalized Google multi-login slot ("" for /app or /u/0,
	// "1" for /u/1, etc.).
	AuthUser string
	// AccountID is the short SHA-256 hex (12 chars) of the stable Google
	// account identifier (Gaia ID or email), independent of /u/N order.
	AccountID string
	// AccountEmail is the best-effort email of the active account parsed from
	// the Gemini Web HTML. It is never logged and only returned on the
	// authenticated admin endpoints.
	AccountEmail string
	// PSIDTSFingerprint is the first cookieFingerprintLen hex characters of the
	// SHA-256 of __Secure-1PSIDTS, used to detect local browser session rotation.
	PSIDTSFingerprint string
	// Healthy reports whether the live session passed its last verification.
	Healthy bool
	// LastError is a sanitized short reason when Healthy is false.
	LastError string
	// LastCheckedAt is when the live session was last verified with Google.
	LastCheckedAt time.Time
}

// normalizeAuthUser canonicalizes a Google multi-login slot so "" and "0" both
// represent the default slot (""), matching geminiAccountURL and
// geminiSourcePath. Non-empty values must contain only ASCII digits.
func normalizeAuthUser(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "0" {
		return "", nil
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", &CookieValidationError{Reason: "auth_user must be empty or a non-negative integer"}
		}
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return "", &CookieValidationError{Reason: "auth_user must be empty or a non-negative integer"}
	}
	if n == 0 {
		return "", nil
	}
	return strconv.Itoa(n), nil
}

// UpdateCookies validates a complete browser Cookie header and, only once it
// has been accepted by Google, swaps it in as the live session. The swap is
// guarded by the cookie lock so concurrent requests and the rotation loop never
// observe a half-updated pair. Validation failures leave the current session
// untouched.
//
// Pushing the __Secure-1PSIDTS and auth_user of a healthy live session
// returns a no-op: browser extensions push on every cookie change and that must
// not turn into a burst of Google session checks. An unhealthy session or a
// different auth_user is checked again, so re-pushing can recover or switch
// account slots.
//
// A nil authUser keeps the account slot in use; "" and "0" select the default
// slot.
//
// The pushed header replaces GEMINI_COOKIES as the base of later session
// refreshes and is saved, so it survives a restart (see loadPushedSession).
func (c *Client) UpdateCookies(ctx context.Context, cookieHeader string, authUser *string) (CookieUpdateResult, error) {
	header := strings.TrimSpace(cookieHeader)
	psid := cleanCookie(cookieHeaderValue(header, "__Secure-1PSID"))
	psidts := cleanCookie(cookieHeaderValue(header, "__Secure-1PSIDTS"))

	// Same requirements as Init: the pair is what the session needs.
	if psid == "" {
		return CookieUpdateResult{}, &CookieValidationError{Reason: "cookies must include __Secure-1PSID"}
	}
	if psidts == "" {
		return CookieUpdateResult{}, &CookieValidationError{Reason: "cookies must include __Secure-1PSIDTS"}
	}
	normalizedAuthUser := ""
	if authUser != nil {
		var err error
		if normalizedAuthUser, err = normalizeAuthUser(*authUser); err != nil {
			return CookieUpdateResult{}, err
		}
	}

	// One session change at a time: Init, the refresh loop and other pushes
	// wait, so none of them interleaves with this check and swap.
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()

	c.cookies.mu.RLock()
	currentPSIDTS := c.cookies.Secure1PSIDTS
	currentUpdatedAt := c.cookies.UpdatedAt
	currentSource := c.cookies.Source
	c.cookies.mu.RUnlock()
	c.mu.RLock()
	currentAuthUser := c.authUser
	currentAccountID := c.accountID
	currentAccountEmail := c.accountEmail
	currentLastCheckedAt := c.lastCheckedAt
	c.mu.RUnlock()
	if authUser == nil {
		normalizedAuthUser = currentAuthUser
	}

	if psidts == currentPSIDTS && normalizedAuthUser == currentAuthUser && c.IsHealthy() {
		c.log.Debug("Cookie update skipped; __Secure-1PSIDTS and auth_user are already in use",
			zap.String("source", CookieSourceAdminAPI),
			zap.String("auth_user", currentAuthUser))
		return CookieUpdateResult{
			Status:            CookieUpdateNoop,
			UpdatedAt:         currentUpdatedAt,
			Source:            currentSource,
			AuthUser:          currentAuthUser,
			AccountID:         currentAccountID,
			AccountEmail:      currentAccountEmail,
			PSIDTSFingerprint: cookieFingerprint(currentPSIDTS),
			Healthy:           true,
			LastCheckedAt:     currentLastCheckedAt,
		}, nil
	}

	// Validate against Google before touching any live state.
	probe, err := c.checkSession(ctx, header, psid, psidts, normalizedAuthUser)
	if err != nil {
		return CookieUpdateResult{}, err
	}

	// Validation passed: swap the pair atomically. SaveCachedCookies is called
	// while the write lock is held, mirroring RotateCookies, so the cache and
	// the in-memory pair cannot disagree.
	c.cookies.mu.Lock()
	c.cookies.Secure1PSID = psid
	c.cookies.Secure1PSIDTS = psidts
	c.cookies.UpdatedAt = time.Now()
	c.cookies.Source = CookieSourceAdminAPI
	updatedAt := c.cookies.UpdatedAt
	if saveErr := c.SaveCachedCookies(); saveErr != nil {
		// The session is already live; a cache write failure must not fail the
		// request. The next rotation will retry the write.
		c.log.Warn("Failed to persist updated cookies",
			zap.String("source", CookieSourceAdminAPI),
			zap.Error(saveErr))
	}
	c.cookies.mu.Unlock()

	// Adopt the request-facing session state so in-flight work draining after
	// the swap and all new requests use the validated session. The pushed
	// header also replaces GEMINI_COOKIES as the base of later refreshes, or
	// the next one would bring back the old SID/SAPISID next to the new pair.
	c.mu.Lock()
	c.configuredCookieHeader = stripBlockedCookies(header)
	c.authUser = normalizedAuthUser
	if probe != nil {
		// The probe's header already carries the cookies Google set while
		// checking the session; start later refreshes from it.
		c.configuredCookieHeader = probe.cookieHeader
		c.at = probe.at
		c.pushID = probe.pushID
		c.buildLabel = probe.buildLabel
		c.sessionID = probe.sessionID
		c.language = probe.language
		c.accountID = probe.accountID
		c.accountEmail = probe.accountEmail
		c.cachedModels = probe.cachedModels
		c.cookieHeader = probe.cookieHeader
	} else {
		c.cookieHeader = mergeCookieHeaders(header,
			fmt.Sprintf("__Secure-1PSID=%s; __Secure-1PSIDTS=%s", psid, psidts))
	}
	accountID := c.accountID
	accountEmail := c.accountEmail
	c.healthy = true
	c.lastError = ""
	c.lastCheckedAt = updatedAt
	c.mu.Unlock()

	if probe != nil {
		c.syncCookiePair(probe.cookieHeader)
	}
	c.saveLiveSession()
	// Keep the pushed session rotated even when Init failed and never started
	// the refresh loop.
	c.ensureAutoRefresh()

	c.cookies.mu.RLock()
	psidtsFingerprint := cookieFingerprint(c.cookies.Secure1PSIDTS)
	c.cookies.mu.RUnlock()

	c.log.Info("Gemini session cookies updated",
		zap.String("source", CookieSourceAdminAPI),
		zap.String("auth_user", normalizedAuthUser),
		zap.Time("updated_at", updatedAt))

	return CookieUpdateResult{
		Status:            CookieUpdateApplied,
		UpdatedAt:         updatedAt,
		Source:            CookieSourceAdminAPI,
		AuthUser:          normalizedAuthUser,
		AccountID:         accountID,
		AccountEmail:      accountEmail,
		PSIDTSFingerprint: psidtsFingerprint,
		Healthy:           true,
		LastCheckedAt:     updatedAt,
	}, nil
}

// CookieStatus returns a redacted snapshot of the live session.
func (c *Client) CookieStatus() CookieStatus {
	c.cookies.mu.RLock()
	fingerprint := cookieFingerprint(c.cookies.Secure1PSID)
	psidtsFingerprint := cookieFingerprint(c.cookies.Secure1PSIDTS)
	updatedAt := c.cookies.UpdatedAt
	source := c.cookies.Source
	c.cookies.mu.RUnlock()
	c.mu.RLock()
	authUser := c.authUser
	accountID := c.accountID
	accountEmail := c.accountEmail
	healthy := c.healthy
	lastError := c.lastError
	lastCheckedAt := c.lastCheckedAt
	c.mu.RUnlock()

	age := time.Duration(0)
	if !updatedAt.IsZero() {
		if since := time.Since(updatedAt); since > 0 {
			age = since
		}
	}

	return CookieStatus{
		Fingerprint:       fingerprint,
		PSIDTSFingerprint: psidtsFingerprint,
		CacheAge:          age,
		UpdatedAt:         updatedAt,
		Source:            source,
		AuthUser:          authUser,
		AccountID:         accountID,
		AccountEmail:      accountEmail,
		Healthy:           healthy,
		LastError:         lastError,
		LastCheckedAt:     lastCheckedAt,
	}
}

// CheckSession runs a single live Google verification against the currently
// loaded session, updates health metadata, and returns the updated status.
// Validation rejections mark the session unhealthy and return the updated
// status with a nil error; transient network failures return
// *CookieSessionCheckError without overwriting the current healthy flag.
func (c *Client) CheckSession(ctx context.Context) (CookieStatus, error) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()

	c.cookies.mu.RLock()
	psid := c.cookies.Secure1PSID
	psidts := c.cookies.Secure1PSIDTS
	c.cookies.mu.RUnlock()

	if psid == "" {
		return CookieStatus{}, nil
	}

	c.mu.RLock()
	header := c.cookieHeader
	if header == "" {
		header = c.configuredCookieHeader
	}
	authUser := c.authUser
	c.mu.RUnlock()

	if header == "" {
		header = fmt.Sprintf("__Secure-1PSID=%s; __Secure-1PSIDTS=%s", psid, psidts)
	}

	probe, err := c.checkSession(ctx, header, psid, psidts, authUser)
	checkedAt := time.Now()
	if err != nil {
		var checkErr *CookieSessionCheckError
		if errors.As(err, &checkErr) {
			return c.CookieStatus(), checkErr
		}
		c.mu.Lock()
		c.healthy = false
		c.lastError = sanitizeSessionError(err)
		c.lastCheckedAt = checkedAt
		c.mu.Unlock()
		c.log.Warn("Manual Gemini session check failed; marking session unhealthy",
			zap.String("reason", sanitizeSessionError(err)))
		return c.CookieStatus(), nil
	}

	c.mu.Lock()
	if probe != nil {
		c.configuredCookieHeader = probe.cookieHeader
		c.at = probe.at
		c.pushID = probe.pushID
		c.buildLabel = probe.buildLabel
		c.sessionID = probe.sessionID
		c.language = probe.language
		c.accountID = probe.accountID
		c.accountEmail = probe.accountEmail
		c.cachedModels = probe.cachedModels
		c.cookieHeader = probe.cookieHeader
	}
	c.healthy = true
	c.lastError = ""
	c.lastCheckedAt = checkedAt
	c.mu.Unlock()

	if probe != nil {
		c.syncCookiePair(probe.cookieHeader)
		c.saveLiveSession()
	}

	c.log.Info("Manual Gemini session check succeeded",
		zap.String("auth_user", authUser))
	return c.CookieStatus(), nil
}

// sanitizeSessionError converts a raw session check error into a short,
// secret-free reason safe for returning on the admin status endpoints.
func sanitizeSessionError(err error) string {
	if err == nil {
		return ""
	}
	classified := classifySessionError(err)
	var invalid *CookieValidationError
	if errors.As(classified, &invalid) {
		return invalid.Reason
	}
	var check *CookieSessionCheckError
	if errors.As(classified, &check) {
		return "could not reach Google to verify session"
	}
	return "session verification failed"
}

// checkSession runs the same live Google check Init performs. On success it
// returns a detached client holding the freshly discovered session state, or
// nil when the check is provided by a test seam.
func (c *Client) checkSession(ctx context.Context, header, psid, psidts, authUser string) (*Client, error) {
	if c.sessionValidator != nil {
		if err := c.sessionValidator(ctx, header); err != nil {
			return nil, classifySessionError(err)
		}
		return nil, nil
	}

	probe := &Client{
		httpClient:             req.NewClient().SetTimeout(10 * time.Minute).SetCommonHeaders(DefaultHeaders),
		cookies:                &CookieStore{Secure1PSID: psid, Secure1PSIDTS: psidts, UpdatedAt: time.Now()},
		configuredCookieHeader: header,
		authUser:               authUser,
		verifyAuthUser:         true,
		log:                    c.log,
	}
	if err := probe.refreshSessionToken(ctx); err != nil {
		return nil, classifySessionError(err)
	}
	return probe, nil
}

// classifySessionError separates "these cookies are bad" (4xx) from "Google
// could not be reached" (5xx). Rejection details are never echoed back to the
// caller, so no upstream payload can leak cookie material.
func classifySessionError(err error) error {
	var invalid *CookieValidationError
	var check *CookieSessionCheckError
	if errors.As(err, &invalid) || errors.As(err, &check) {
		return err
	}

	msg := err.Error()
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(msg, "failed to reach gemini app") ||
		strings.Contains(msg, "failed to discover Gemini models") {
		return &CookieSessionCheckError{Err: err}
	}
	return &CookieValidationError{Reason: "cookies rejected by Google"}
}

// cookieHeaderValue extracts a cookie value from a Cookie header string.
func cookieHeaderValue(header, wanted string) string {
	for _, pair := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && strings.TrimSpace(name) == wanted {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// cookieFingerprint returns the short, non-reversible identifier of a PSID.
func cookieFingerprint(psid string) string {
	if psid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(psid))
	return hex.EncodeToString(sum[:])[:cookieFingerprintLen]
}

// pushedSessionFile keeps the live session, next to the __Secure-1PSIDTS
// cache, so it survives a restart. It is written when a session is pushed
// through UpdateCookies and again whenever Google hands out new cookie values
// for it (see saveLiveSession).
var pushedSessionFile = filepath.Join(".cookies", "pushed-session.json")

// pushedSession is the on-disk form of the live session. EnvHash is the
// cookieHeaderHash of GEMINI_COOKIES when the session was saved. Source is
// the CookieStore.Source at that time; files written before it existed are
// pushed sessions. AuthUser is a pointer so legacy files that predate the
// field (nil) keep GEMINI_AUTH_USER from .env while explicit "" resets to slot 0.
// EnvAuthUser is GEMINI_AUTH_USER when the session was saved; once it is
// edited, the edited value wins over AuthUser.
type pushedSession struct {
	CookieHeader string    `json:"cookie_header"`
	EnvHash      string    `json:"env_hash"`
	UpdatedAt    time.Time `json:"updated_at"`
	Source       string    `json:"source,omitempty"`
	AuthUser     *string   `json:"auth_user,omitempty"`
	EnvAuthUser  string    `json:"env_auth_user,omitempty"`
	AccountID    string    `json:"account_id,omitempty"`
	AccountEmail string    `json:"account_email,omitempty"`
}

// cookieHeaderHash fingerprints a GEMINI_COOKIES value without storing it.
func cookieHeaderHash(header string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(header)))
	return hex.EncodeToString(sum[:])
}

// loadPushedSession returns the saved live session, provided GEMINI_COOKIES
// is unchanged since it was saved. An edited GEMINI_COOKIES means the
// operator picked a session after that, so it wins and the saved one is
// ignored.
func (c *Client) loadPushedSession() (pushedSession, bool) {
	data, err := os.ReadFile(pushedSessionFile)
	if err != nil {
		return pushedSession{}, false
	}
	var pushed pushedSession
	if err := json.Unmarshal(data, &pushed); err != nil || pushed.EnvHash != c.envCookieHash {
		return pushedSession{}, false
	}
	if cookieHeaderValue(pushed.CookieHeader, "__Secure-1PSID") == "" ||
		cookieHeaderValue(pushed.CookieHeader, "__Secure-1PSIDTS") == "" {
		return pushedSession{}, false
	}
	return pushed, true
}

// usePushedSession makes the saved live session the starting point of Init in
// place of GEMINI_COOKIES.
func (c *Client) usePushedSession(pushed pushedSession) {
	c.mu.Lock()
	c.configuredCookieHeader = stripBlockedCookies(pushed.CookieHeader)
	if pushed.AuthUser != nil && pushed.EnvAuthUser == c.envAuthUser {
		if normalized, err := normalizeAuthUser(*pushed.AuthUser); err == nil {
			c.authUser = normalized
			c.accountID = pushed.AccountID
			c.accountEmail = pushed.AccountEmail
		}
	}
	authUser := c.authUser
	c.mu.Unlock()

	c.cookies.mu.Lock()
	c.cookies.Secure1PSID = cleanCookie(cookieHeaderValue(pushed.CookieHeader, "__Secure-1PSID"))
	c.cookies.Secure1PSIDTS = cleanCookie(cookieHeaderValue(pushed.CookieHeader, "__Secure-1PSIDTS"))
	c.cookies.UpdatedAt = pushed.UpdatedAt
	c.cookies.Source = pushed.Source
	if c.cookies.Source == "" {
		c.cookies.Source = CookieSourceAdminAPI
	}
	c.cookies.mu.Unlock()

	c.log.Info("Resuming the saved live session; GEMINI_COOKIES is unchanged since it was saved",
		zap.String("source", pushed.Source),
		zap.String("auth_user", authUser),
		zap.Time("updated_at", pushed.UpdatedAt))
}
