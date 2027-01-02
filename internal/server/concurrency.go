package server

import (
	"bufio"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

// isInferenceRequest reports whether a request reaches Gemini Web for an
// answer. Every inference endpoint is a POST; model lists, job status, file
// downloads and deletes are not, and neither is the Claude token count, which
// is computed locally. Only inference requests are capped and paced, so a
// status poll or a model list never waits behind a long generation.
func isInferenceRequest(c fiber.Ctx) bool {
	return c.Method() == fiber.MethodPost && !strings.HasSuffix(c.Path(), "/count_tokens")
}

// inferenceOnly lets every request that is not an inference request skip h.
func inferenceOnly(h fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		if !isInferenceRequest(c) {
			return c.Next()
		}
		return h(c)
	}
}

// streamDoneKey is the Locals key under which SetBodyStreamWriter leaves the
// streamDone of a streamed response.
const streamDoneKey = "server.streamDone"

// streamDone runs hooks once a stream writer has returned.
type streamDone struct {
	mu       sync.Mutex
	finished bool
	hooks    []func()
}

func (s *streamDone) finish() {
	s.mu.Lock()
	s.finished = true
	hooks := s.hooks
	s.hooks = nil
	s.mu.Unlock()
	for _, hook := range hooks {
		hook()
	}
}

func (s *streamDone) onDone(hook func()) {
	s.mu.Lock()
	if !s.finished {
		s.hooks = append(s.hooks, hook)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	hook()
}

// SetBodyStreamWriter streams the response body like
// RequestCtx().SetBodyStreamWriter, and lets the inference guard know when sw
// has returned. A streaming handler returns before its writer runs, and the
// writer is where the upstream call happens, so without this the guard would
// free the request's slot, and start its pacing gap, while the call is still
// running. Every streaming inference handler must use it.
func SetBodyStreamWriter(c fiber.Ctx, sw func(w *bufio.Writer)) {
	sd := &streamDone{}
	c.Locals(streamDoneKey, sd)
	c.RequestCtx().SetBodyStreamWriter(func(w *bufio.Writer) {
		defer sd.finish()
		sw(w)
	})
}

// afterResponse runs done once the request has really finished: when the
// stream writer of a response streamed through SetBodyStreamWriter has
// returned, otherwise when the handler chain returns.
func afterResponse(c fiber.Ctx, done func()) {
	if sd, ok := c.Locals(streamDoneKey).(*streamDone); ok {
		sd.onDone(done)
		return
	}
	done()
}

// concurrencyLimit caps how many inference requests may be in flight at once.
//
// Gemini Web rejects parallel requests from one session with BardErrorInfo
// code [8 1095] (bot protection), so a burst that the per-minute limiter
// allows still fails upstream. Serialising the requests is what keeps a
// single cookie session looking like ordinary human use.
//
// Extra requests wait for a slot up to waitFor before being rejected, so a
// burst is queued rather than dropped. A slot is held until the response,
// streamed or not, has finished.
func concurrencyLimit(max int, waitFor time.Duration, log *zap.Logger) fiber.Handler {
	if max <= 0 {
		return func(c fiber.Ctx) error { return c.Next() }
	}

	sem := make(chan struct{}, max)
	run := func(c fiber.Ctx) error {
		released := false
		release := func() {
			if !released {
				released = true
				<-sem
			}
		}
		defer func() {
			if r := recover(); r != nil {
				release()
				panic(r)
			}
		}()
		err := c.Next()
		if err != nil {
			release()
			return err
		}
		afterResponse(c, release)
		return nil
	}

	return func(c fiber.Ctx) error {
		// Take a free slot at once, so a wait of 0 never rejects a request
		// while a slot is open.
		select {
		case sem <- struct{}{}:
			return run(c)
		default:
		}

		timer := time.NewTimer(waitFor)
		defer timer.Stop()

		select {
		case sem <- struct{}{}:
			return run(c)
		case <-c.Context().Done():
			return c.Context().Err()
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
// The concurrency limit runs before the pacer in the guard chain. With
// GEMINI_MAX_CONCURRENT=1 only one request is ever inside the pacer, so the
// spacing is exact and needs no queue of its own; with a higher cap the
// requests that run side by side are spaced from the same previous end.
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
// The end of a request is recorded when its response, streamed or not, has
// finished.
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

	err := c.Next()
	if err != nil {
		p.markEnd(time.Now())
		return err
	}
	afterResponse(c, func() { p.markEnd(time.Now()) })
	return nil
}
