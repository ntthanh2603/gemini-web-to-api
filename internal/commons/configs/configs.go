package configs

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type Config struct {
	Gemini    GeminiConfig
	Claude    ClaudeConfig
	OpenAI    OpenAIConfig
	Server    ServerConfig
	RateLimit RateLimitConfig
	LogLevel  string
}

type RateLimitConfig struct {
	Enabled     bool
	WindowMs    int
	MaxRequests int
}

type GeminiConfig struct {
	Secure1PSID         string
	Secure1PSIDTS       string
	AuthUser            string
	RefreshInterval     int
	VideoTimeoutMinutes int
	MaxRetries          int
	Cookies             string
	Temporary           bool
	// FirstResponseTimeoutSeconds aborts and retries a generation when Gemini
	// sends no answer within this many seconds (default 180, 0 disables).
	FirstResponseTimeoutSeconds int
	// StreamIdleTimeoutSeconds aborts and retries a generation whose stream goes
	// quiet for this many seconds after the answer started (default 60, 0 disables).
	StreamIdleTimeoutSeconds int
	// ErrorReplies are extra canned failure replies (besides the built-in ones)
	// that are retried instead of being returned as an answer.
	ErrorReplies []string
	// CookieAPIKey enables the authenticated POST /admin/cookies endpoint used
	// by browser extensions to push a fresh session. When empty the route is
	// not registered at all.
	CookieAPIKey string
	// MaxConcurrent caps inference requests in flight. Gemini Web rejects
	// parallel requests from one session as bot traffic, so this keeps the
	// session looking like ordinary human use. 0 disables the cap.
	MaxConcurrent int
	// ConcurrencyWaitSeconds is how long a request waits for a free slot
	// before it is rejected.
	ConcurrencyWaitSeconds int
	// MinGapMs and MaxGapMs bound a random pause taken before a request is
	// sent upstream. A fixed cadence looks automated; a jittered one does
	// not. 0 disables the gap.
	MinGapMs int
	MaxGapMs int
	// SSEKeepAliveSeconds is both the grace period before flushing SSE
	// response headers and the interval between ": keep-alive" SSE comments
	// while waiting for slow upstream replies (default 15, 0 disables).
	SSEKeepAliveSeconds int
}

type ClaudeConfig struct {
	APIKey  string
	Model   string
	Cookies string
}

type OpenAIConfig struct {
	APIKey  string
	Model   string
	Cookies string
}

type ServerConfig struct {
	Port string
}

const (
	defaultServerPort            = "4981"
	defaultGeminiRefreshInterval = 1440
	// Rotating cookies more often than this looks automated to Google and
	// tends to get the session flagged or blocked.
	minGeminiRefreshInterval = 10
	// Only one video job runs at a time, so the timeout is also how long a
	// stuck job keeps other video requests busy; the cap bounds that.
	defaultGeminiVideoTimeoutMinutes = 10
	maxGeminiVideoTimeoutMinutes     = 60
	defaultGeminiMaxRetries          = 3
	// Generous enough for slow thinking models, yet far below the 5-minute
	// HTTP client timeout a stalled Gemini Web stream otherwise runs into.
	defaultGeminiFirstResponseTimeoutSeconds = 180
	defaultGeminiStreamIdleTimeoutSeconds    = 60
	defaultLogLevel                          = "info"
	// The concurrency cap and the pacing are off by default, so upgrading
	// does not change how requests are handled. The README and .env.example
	// suggest GEMINI_MAX_CONCURRENT=1 and a 1500-4000 ms gap for a session
	// that Gemini Web starts treating as bot traffic.
	defaultGeminiMinGapMs               = 0
	defaultGeminiMaxGapMs               = 0
	defaultGeminiMaxConcurrent          = 0
	defaultGeminiConcurrencyWaitSeconds = 120
	defaultGeminiSSEKeepAliveSeconds    = 15
)

func New() (*Config, error) {
	// Load .env file if it exists
	_ = godotenv.Load()

	var cfg Config

	// Server
	cfg.Server.Port = getEnv("PORT", defaultServerPort)

	// General
	cfg.LogLevel = getEnv("LOG_LEVEL", defaultLogLevel)

	// Rate Limit
	cfg.RateLimit.Enabled = getEnvBool("RATE_LIMIT_ENABLED", false)
	cfg.RateLimit.WindowMs = getEnvInt("RATE_LIMIT_WINDOW_MS", 60000)
	cfg.RateLimit.MaxRequests = getEnvInt("RATE_LIMIT_MAX_REQUESTS", 10)

	// Gemini
	cfg.Gemini.Cookies = os.Getenv("GEMINI_COOKIES")
	cfg.Gemini.AuthUser = strings.TrimSpace(os.Getenv("GEMINI_AUTH_USER"))
	cfg.Gemini.CookieAPIKey = strings.TrimSpace(os.Getenv("GEMINI_COOKIE_API_KEY"))
	cfg.Gemini.Secure1PSID = cookieValue(cfg.Gemini.Cookies, "__Secure-1PSID")
	cfg.Gemini.Secure1PSIDTS = cookieValue(cfg.Gemini.Cookies, "__Secure-1PSIDTS")
	cfg.Gemini.RefreshInterval = getEnvInt("GEMINI_REFRESH_INTERVAL", defaultGeminiRefreshInterval)
	if cfg.Gemini.RefreshInterval <= 0 {
		cfg.Gemini.RefreshInterval = defaultGeminiRefreshInterval
	} else if cfg.Gemini.RefreshInterval < minGeminiRefreshInterval {
		cfg.Gemini.RefreshInterval = minGeminiRefreshInterval
	}
	cfg.Gemini.VideoTimeoutMinutes = getEnvInt("GEMINI_VIDEO_TIMEOUT_MINUTES", defaultGeminiVideoTimeoutMinutes)
	if cfg.Gemini.VideoTimeoutMinutes <= 0 {
		cfg.Gemini.VideoTimeoutMinutes = defaultGeminiVideoTimeoutMinutes
	} else if cfg.Gemini.VideoTimeoutMinutes > maxGeminiVideoTimeoutMinutes {
		cfg.Gemini.VideoTimeoutMinutes = maxGeminiVideoTimeoutMinutes
	}
	cfg.Gemini.MaxRetries = getEnvInt("GEMINI_MAX_RETRIES", defaultGeminiMaxRetries)
	cfg.Gemini.Temporary = getEnvBool("GEMINI_TEMPORARY", false)
	// Unset or invalid values use the defaults; 0 or a negative value disables.
	cfg.Gemini.FirstResponseTimeoutSeconds = max(getEnvInt("GEMINI_FIRST_RESPONSE_TIMEOUT_SECONDS", defaultGeminiFirstResponseTimeoutSeconds), 0)
	cfg.Gemini.StreamIdleTimeoutSeconds = max(getEnvInt("GEMINI_STREAM_IDLE_TIMEOUT_SECONDS", defaultGeminiStreamIdleTimeoutSeconds), 0)
	for _, reply := range strings.Split(getEnv("GEMINI_ERROR_REPLIES", ""), "|") {
		if reply = strings.TrimSpace(reply); reply != "" {
			cfg.Gemini.ErrorReplies = append(cfg.Gemini.ErrorReplies, reply)
		}
	}
	if cfg.Gemini.AuthUser != "" {
		if n, err := strconv.Atoi(cfg.Gemini.AuthUser); err != nil || n < 0 {
			return nil, fmt.Errorf("invalid GEMINI_AUTH_USER value: %q (must be a non-negative account slot)", cfg.Gemini.AuthUser)
		}
	}
	cfg.Gemini.MaxConcurrent = getEnvInt("GEMINI_MAX_CONCURRENT", defaultGeminiMaxConcurrent)
	if cfg.Gemini.MaxConcurrent < 0 {
		cfg.Gemini.MaxConcurrent = 0
	}
	cfg.Gemini.ConcurrencyWaitSeconds = getEnvInt("GEMINI_CONCURRENCY_WAIT_SECONDS", defaultGeminiConcurrencyWaitSeconds)
	if cfg.Gemini.ConcurrencyWaitSeconds < 0 {
		cfg.Gemini.ConcurrencyWaitSeconds = 0
	}
	cfg.Gemini.MinGapMs = max(getEnvInt("GEMINI_MIN_GAP_MS", defaultGeminiMinGapMs), 0)
	cfg.Gemini.MaxGapMs = max(getEnvInt("GEMINI_MAX_GAP_MS", defaultGeminiMaxGapMs), 0)
	if cfg.Gemini.MaxGapMs < cfg.Gemini.MinGapMs {
		cfg.Gemini.MaxGapMs = cfg.Gemini.MinGapMs
	}
	cfg.Gemini.SSEKeepAliveSeconds = max(getEnvInt("GEMINI_SSE_KEEPALIVE_SECONDS", defaultGeminiSSEKeepAliveSeconds), 0)

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func cookieValue(header, wanted string) string {
	for _, pair := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && strings.TrimSpace(name) == wanted {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// Validate checks if the configuration has required values
func (c *Config) Validate() error {
	var missingVars []string

	if strings.TrimSpace(c.Gemini.Cookies) == "" {
		missingVars = append(missingVars, "GEMINI_COOKIES")
	} else if c.Gemini.Secure1PSID == "" || c.Gemini.Secure1PSIDTS == "" {
		return fmt.Errorf("GEMINI_COOKIES must contain __Secure-1PSID and __Secure-1PSIDTS")
	}

	// Check Server port is valid
	if c.Server.Port == "" {
		c.Server.Port = defaultServerPort
	}

	if _, err := strconv.Atoi(c.Server.Port); err != nil {
		return fmt.Errorf("invalid PORT value: %q (must be a number)", c.Server.Port)
	}

	if len(missingVars) > 0 {
		return fmt.Errorf("missing required environment variables: %v. Please set them before running the application", missingVars)
	}

	return nil
}

func getEnv(key, defaultValue string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	valueStr := os.Getenv(key)
	if valueStr == "" {
		return defaultValue
	}
	value, err := strconv.Atoi(valueStr)
	if err != nil {
		return defaultValue
	}
	return value
}

func getEnvBool(key string, defaultValue bool) bool {
	valueStr := os.Getenv(key)
	if valueStr == "" {
		return defaultValue
	}
	value, err := strconv.ParseBool(valueStr)
	if err != nil {
		return defaultValue
	}
	return value
}
