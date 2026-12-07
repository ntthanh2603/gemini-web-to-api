package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/configs"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func trackPeak(inFlight, peak *int32) func() {
	cur := atomic.AddInt32(inFlight, 1)
	for {
		old := atomic.LoadInt32(peak)
		if cur <= old || atomic.CompareAndSwapInt32(peak, old, cur) {
			break
		}
	}
	return func() { atomic.AddInt32(inFlight, -1) }
}

// A streaming handler returns before its stream writer runs, and the writer is
// where the upstream call happens. The slot must be held until the stream ends.
func TestInferenceGuardHoldsSlotForStreamedResponse(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Gemini.MaxConcurrent = 1
	cfg.Gemini.ConcurrencyWaitSeconds = 10

	app := fiber.New()
	var inFlight, peak int32
	group := app.Group("/v1", NewInferenceGuard(cfg, zap.NewNop())...)
	group.Post("/chat", func(c fiber.Ctx) error {
		SetBodyStreamWriter(c, func(w *bufio.Writer) {
			done := trackPeak(&inFlight, &peak)
			time.Sleep(100 * time.Millisecond)
			done()
			_, _ = w.WriteString("data: done\n\n")
		})
		return nil
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	defer func() { _ = app.Shutdown() }()

	url := "http://" + ln.Addr().String() + "/v1/chat"
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(url, "application/json", nil)
			if err != nil {
				t.Errorf("request failed: %v", err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "data: done\n\n" {
				t.Errorf("response = %d %q", resp.StatusCode, body)
			}
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("peak concurrent streams was %d, want 1", got)
	}
}

// Model lists, job status polls and the local token count never reach Gemini
// for an answer, so they must not wait for a slot or a gap.
func TestInferenceGuardSkipsNonInferenceRequests(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Gemini.MaxConcurrent = 1
	cfg.Gemini.ConcurrencyWaitSeconds = 0
	cfg.Gemini.MinGapMs = 2000
	cfg.Gemini.MaxGapMs = 2000

	app := fiber.New()
	group := app.Group("/v1", NewInferenceGuard(cfg, zap.NewNop())...)
	release := make(chan struct{})
	group.Post("/chat", func(c fiber.Ctx) error {
		<-release
		return c.SendString("ok")
	})
	group.Get("/models", func(c fiber.Ctx) error { return c.SendString("models") })
	group.Post("/messages/count_tokens", func(c fiber.Ctx) error { return c.SendString("0") })

	// Hold the only slot with an inference request.
	chatDone := make(chan struct{})
	go func() {
		defer close(chatDone)
		_, _ = app.Test(httptest.NewRequest("POST", "/v1/chat", nil), fiber.TestConfig{Timeout: 0})
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	for _, r := range []struct{ method, path string }{{"GET", "/v1/models"}, {"POST", "/v1/messages/count_tokens"}} {
		resp, err := app.Test(httptest.NewRequest(r.method, r.path, nil))
		if err != nil {
			t.Fatalf("%s %s failed: %v", r.method, r.path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d, want 200", r.method, r.path, resp.StatusCode)
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("non-inference requests took %v, want no wait", elapsed)
	}
	close(release)
	<-chatDone
}

// With no wait configured, a free slot must still be taken, never rejected.
func TestConcurrencyLimitZeroWaitTakesFreeSlot(t *testing.T) {
	app := fiber.New()
	app.Post("/x", concurrencyLimit(1, 0, zap.NewNop()), func(c fiber.Ctx) error { return c.SendString("ok") })
	for i := 0; i < 50; i++ {
		resp, err := app.Test(httptest.NewRequest("POST", "/x", nil))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i, resp.StatusCode)
		}
	}
}
