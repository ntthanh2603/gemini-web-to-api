package server

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func TestConcurrencyLimitSerialises(t *testing.T) {
	app := fiber.New()
	var inFlight, peak int32

	app.Get("/v1/test", concurrencyLimit(1, 5*time.Second, zap.NewNop()), func(c fiber.Ctx) error {
		cur := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		return c.SendString("ok")
	})

	done := make(chan struct{})
	for i := 0; i < 5; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			resp, err := app.Test(httptest.NewRequest("GET", "/v1/test", nil))
			if err != nil {
				t.Errorf("request failed: %v", err)
				return
			}
			if resp.StatusCode != fiber.StatusOK {
				t.Errorf("got status %d, want %d", resp.StatusCode, fiber.StatusOK)
			}
		}()
	}
	for i := 0; i < 5; i++ {
		<-done
	}

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("peak in-flight was %d, want 1", got)
	}
}

func TestConcurrencyLimitRejectsAfterWait(t *testing.T) {
	app := fiber.New()
	release := make(chan struct{})

	app.Get("/v1/test", concurrencyLimit(1, 50*time.Millisecond, zap.NewNop()), func(c fiber.Ctx) error {
		<-release
		return c.SendString("ok")
	})

	held := make(chan struct{})
	go func() {
		app.Test(httptest.NewRequest("GET", "/v1/test", nil))
		close(held)
	}()
	time.Sleep(100 * time.Millisecond)

	resp, err := app.Test(httptest.NewRequest("GET", "/v1/test", nil))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.StatusCode != fiber.StatusTooManyRequests {
		t.Fatalf("got status %d, want %d", resp.StatusCode, fiber.StatusTooManyRequests)
	}
	close(release)
	<-held
}

func TestConcurrencyLimitDisabled(t *testing.T) {
	app := fiber.New()
	app.Get("/v1/test", concurrencyLimit(0, time.Second, zap.NewNop()), func(c fiber.Ctx) error {
		return c.SendString("ok")
	})
	resp, err := app.Test(httptest.NewRequest("GET", "/v1/test", nil))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("got status %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
}

func TestConcurrencyLimitExitsOnContextCancel(t *testing.T) {
	app := fiber.New()
	release := make(chan struct{})
	var reqCount atomic.Int32

	app.Get("/v1/test", func(c fiber.Ctx) error {
		if reqCount.Add(1) == 2 {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()
			c.SetContext(ctx)
		}
		return c.Next()
	}, concurrencyLimit(1, 5*time.Second, zap.NewNop()), func(c fiber.Ctx) error {
		<-release
		return c.SendString("ok")
	})

	held := make(chan struct{})
	go func() {
		_, _ = app.Test(httptest.NewRequest("GET", "/v1/test", nil))
		close(held)
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	_, _ = app.Test(httptest.NewRequest("GET", "/v1/test", nil))
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("queued request took %v after context cancel, want < 500ms", elapsed)
	}

	close(release)
	<-held
}
