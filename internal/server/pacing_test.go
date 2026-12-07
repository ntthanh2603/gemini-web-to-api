package server

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestRequestPacerSpacesRequests(t *testing.T) {
	p := newRequestPacer(80*time.Millisecond, 120*time.Millisecond)

	// The first request has no predecessor, so it is not delayed.
	if d := p.nextDelay(time.Now()); d != 0 {
		t.Fatalf("first request was delayed by %v", d)
	}

	end := time.Now()
	p.markEnd(end)

	d := p.nextDelay(time.Now())
	if d < 80*time.Millisecond || d > 120*time.Millisecond {
		t.Fatalf("delay %v outside [80ms,120ms]", d)
	}
}

func TestRequestPacerGapCountsFromPreviousEnd(t *testing.T) {
	p := newRequestPacer(100*time.Millisecond, 100*time.Millisecond)

	// A request that ran long ago leaves no wait.
	p.markEnd(time.Now().Add(-time.Second))
	if d := p.nextDelay(time.Now()); d != 0 {
		t.Fatalf("expected no delay after a long idle period, got %v", d)
	}

	// A request that just ended enforces the full gap. One fixed instant is
	// used for both calls, so the clock moving between them cannot shorten it.
	now := time.Now()
	p.markEnd(now)
	if d := p.nextDelay(now); d != 100*time.Millisecond {
		t.Fatalf("delay %v, want the full 100ms gap", d)
	}
	if d := p.nextDelay(now.Add(40 * time.Millisecond)); d != 60*time.Millisecond {
		t.Fatalf("delay 40ms after the end = %v, want 60ms", d)
	}
}

func TestRequestPacerJitters(t *testing.T) {
	p := newRequestPacer(10*time.Millisecond, 100*time.Millisecond)

	seen := map[time.Duration]bool{}
	for i := 0; i < 30; i++ {
		p.markEnd(time.Now())
		d := p.nextDelay(time.Now())
		if d < 10*time.Millisecond || d > 100*time.Millisecond {
			t.Fatalf("delay %v outside bounds", d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("delays were not jittered: %v", seen)
	}
}

func TestPacingDelayActuallyWaits(t *testing.T) {
	app := fiber.New()
	p := newRequestPacer(150*time.Millisecond, 150*time.Millisecond)
	app.Get("/v1/test", p.pacingDelay, func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	// The first request has no predecessor and goes straight through.
	if _, err := app.Test(httptest.NewRequest("GET", "/v1/test", nil)); err != nil {
		t.Fatalf("request failed: %v", err)
	}

	start := time.Now()
	if _, err := app.Test(httptest.NewRequest("GET", "/v1/test", nil)); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("request returned after %v, want at least 150ms", elapsed)
	}
}

func TestRequestPacerDisabledWhenNoGap(t *testing.T) {
	p := newRequestPacer(0, 0)
	if d := p.nextDelay(time.Now()); d != 0 {
		t.Fatalf("expected no delay, got %v", d)
	}
}
