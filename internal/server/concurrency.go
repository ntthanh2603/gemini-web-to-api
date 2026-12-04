package server

import (
	"math/rand"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

// concurrencyLimit caps how many inference requests may be in flight at once.
//
// Gemini Web rejects parallel requests from one session with BardErrorInfo
// code [8 1095] (bot protection), so a burst that the per-minute limiter
// allows still fails upstream. Serialising the requests is what keeps a
// single cookie session looking like ordinary human use.
//
// Extra requests wait for a slot up to waitFor before being rejected, so a
// burst is queued rather than dropped.
func concurrencyLimit(max int, waitFor time.Duration, log *zap.Logger) fiber.Handler {
	if max <= 0 {
		return func(c fiber.Ctx) error { return c.Next() }
	}

	sem := make(chan struct{}, max)
	return func(c fiber.Ctx) error {
		timer := time.NewTimer(waitFor)
		defer timer.Stop()

		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			return c.Next()
		case <-timer.C:
			log.Info("Rejected request over concurrency limit", zap.String("remote_ip", c.IP()), zap.Int("max_in_flight", max))
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"error": fiber.Map{
					"message": "Too many concurrent requests. Retry shortly.",
					"type":    "rate_limit_error",
					"code":    "concurrency_limit",
				},
			})
		}
	}
}

// requestPacer spaces out the requests that reach Gemini Web.
//
// The gap is measured from the end of the previous request, not from the start
// of the next one, so a slow answer does not shorten the quiet period. Its
// length is drawn randomly from [minGap, maxGap]: a fixed cadence is a strong
// bot signal, a jittered one looks like a person reading and typing.
// The concurrency limit runs before the pacer in the guard chain, so only one
// request is ever inside the pacer at a time and the spacing needs no queue
// of its own.
type requestPacer struct {
	mu      sync.Mutex
	min     time.Duration
	max     time.Duration
	lastEnd time.Time
	rnd     *rand.Rand
}

func newRequestPacer(minGap, maxGap time.Duration) *requestPacer {
	if maxGap < minGap {
		maxGap = minGap
	}
	return &requestPacer{
		min: minGap,
		max: maxGap,
		rnd: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// nextDelay returns how long the caller must wait before its request may go
// upstream. The gap is drawn fresh for every request, so the cadence varies.
func (p *requestPacer) nextDelay(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	gap := p.min
	if p.max > p.min {
		gap = p.min + time.Duration(p.rnd.Int63n(int64(p.max-p.min)))
	}
	earliest := p.lastEnd.Add(gap)
	if !earliest.After(now) {
		return 0
	}
	return earliest.Sub(now)
}

// markEnd records when the request that just ran finished, so the next one is
// spaced from that moment.
func (p *requestPacer) markEnd(at time.Time) {
	p.mu.Lock()
	p.lastEnd = at
	p.mu.Unlock()
}

// pacingDelay spaces requests out and is the handler used in the guard chain.
func (p *requestPacer) pacingDelay(c fiber.Ctx) error {
	if p.max <= 0 {
		return c.Next()
	}

	delay := p.nextDelay(time.Now())
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-c.Context().Done():
			timer.Stop()
			return c.Err()
		}
		timer.Stop()
	}

	defer p.markEnd(time.Now())
	return c.Next()
}
