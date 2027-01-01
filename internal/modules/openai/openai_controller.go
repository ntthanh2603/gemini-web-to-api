package openai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"
	"time"

	models "gemini-web-to-api/internal/commons/models"
	utils "gemini-web-to-api/internal/commons/utils"
	"gemini-web-to-api/internal/modules/openai/dto"
	"gemini-web-to-api/internal/modules/providers"
	"gemini-web-to-api/internal/server"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

const (
	defaultSSEKeepAliveInterval = 15 * time.Second
	workerStopGraceTimeout      = 5 * time.Second
)

type OpenAIController struct {
	service              *OpenAIService
	log                  *zap.Logger
	sseKeepAliveInterval time.Duration
}

func NewOpenAIController(service *OpenAIService, log *zap.Logger) *OpenAIController {
	return &OpenAIController{
		service:              service,
		log:                  log,
		sseKeepAliveInterval: defaultSSEKeepAliveInterval,
	}
}

// SetSSEKeepAliveInterval configures both the grace period before flushing SSE
// headers and the interval between ": keep-alive" SSE comments. A non-positive
// duration disables early header flushing and keep-alive comments.
func (h *OpenAIController) SetSSEKeepAliveInterval(d time.Duration) {
	h.sseKeepAliveInterval = d
}

// SetLogger sets the logger for this handler
func (h *OpenAIController) SetLogger(log *zap.Logger) {
	h.log = log
}

// GetModelData returns raw model data for internal use (e.g. unified list)
func (h *OpenAIController) GetModelData() []models.ModelData {
	availableModels := h.service.ListModels()

	var data []models.ModelData
	for _, m := range availableModels {
		data = append(data, models.ModelData{
			ID:          m.ID,
			Object:      "model",
			Created:     m.Created,
			OwnedBy:     m.OwnedBy,
			DisplayName: m.DisplayName,
		})
	}
	return data
}

// HandleModels returns the list of supported models
// @Summary List OpenAI Models
// @Description Returns a list of models supported by the OpenAI-compatible API
// @Tags OpenAI
// @Accept json
// @Produce json
// @Success 200 {object} models.ModelListResponse
// @Router /openai/v1/models [get]
func (h *OpenAIController) HandleModels(c fiber.Ctx) error {
	data := h.GetModelData()

	return c.JSON(models.ModelListResponse{
		Object: "list",
		Data:   data,
	})
}

// HandleModel returns one model using the same resolution rules as generation.
func (h *OpenAIController) HandleModel(c fiber.Ctx) error {
	model, err := h.service.ResolveModel(c.Params("model"))
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	}
	return c.JSON(models.ModelData{ID: model.ID, Object: "model", Created: model.Created, OwnedBy: model.OwnedBy, DisplayName: model.DisplayName})
}

// logRequestError logs a failed request. A model the account does not offer is
// the caller's mistake (HTTP 400), so it is logged without an error stack trace.
func (h *OpenAIController) logRequestError(msg string, err error, model string) {
	var modelErr *providers.ModelSelectionError
	if errors.As(err, &modelErr) {
		if modelErr.Unavailable {
			h.log.Warn(msg, zap.Error(err), zap.String("model", model))
			return
		}
		h.log.Info(msg, zap.Error(err), zap.String("model", model))
		return
	}
	var rejected *providers.RequestRejectedError
	if errors.As(err, &rejected) && rejected.IsInvalidRequest() {
		h.log.Warn(msg, zap.Error(err), zap.String("model", model))
		return
	}
	h.log.Error(msg, zap.Error(err), zap.String("model", model))
}

func openAIRequestError(c fiber.Ctx, err error) error {
	var modelErr *providers.ModelSelectionError
	if errors.As(err, &modelErr) {
		if modelErr.Unavailable {
			return c.Status(fiber.StatusServiceUnavailable).JSON(utils.ErrorToResponse(err, "service_unavailable"))
		}
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	}
	var rejected *providers.RequestRejectedError
	if errors.As(err, &rejected) && rejected.IsInvalidRequest() {
		// The same request fails on every attempt and every account.
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	}
	if errors.Is(err, ErrInvalidToolCall) {
		// Gemini answered, but not with a usable tool call; clients may retry.
		return c.Status(fiber.StatusBadGateway).JSON(utils.ErrorToResponse(err, "api_error"))
	}
	return c.Status(fiber.StatusInternalServerError).JSON(utils.ErrorToResponse(err, "api_error"))
}

// HandleChatCompletions accepts requests in OpenAI format
// @Summary Chat Completions (OpenAI)
// @Description Generates a completion for the chat message. Supports both standard JSON and streaming (SSE) response.
// @Tags OpenAI
// @Accept json
// @Produce json
// @Produce text/event-stream
// @Param request body dto.ChatCompletionRequest true "Chat Completion Request"
// @Success 200 {object} dto.ChatCompletionResponse
// @Success 200 {string} string "SSE stream of dto.ChatCompletionChunk JSON objects"
// @Failure 400 {object} map[string]interface{}
// @Failure 500 {object} map[string]interface{}
// @Router /openai/v1/chat/completions [post]
func (h *OpenAIController) HandleChatCompletions(c fiber.Ctx) error {
	var req dto.ChatCompletionRequest
	if err := c.Bind().Body(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(fmt.Errorf("invalid request body: %w", err), "invalid_request_error"))
	}
	if err := h.service.ValidateChatCompletion(req); err != nil {
		var modelErr *providers.ModelSelectionError
		if errors.As(err, &modelErr) && modelErr.Unavailable {
			return c.Status(fiber.StatusServiceUnavailable).JSON(utils.ErrorToResponse(err, "service_unavailable"))
		}
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	}

	if req.Stream {
		return h.handleChatCompletionStream(c, req)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	response, err := h.service.CreateChatCompletion(ctx, req)
	if err != nil {
		h.logRequestError("CreateChatCompletion failed", err, req.Model)
		return openAIRequestError(c, err)
	}

	return c.JSON(response)
}

type chatCompletionResult struct {
	response *dto.ChatCompletionResponse
	err      error
}

func setSSEHeaders(c fiber.Ctx) {
	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
	c.Set("X-Accel-Buffering", "no")
}

func writeSSEKeepAlive(w *bufio.Writer) error {
	if _, err := w.WriteString(": keep-alive\n\n"); err != nil {
		return err
	}
	return w.Flush()
}

func waitForWorkerStop(cancel context.CancelFunc, workerDone <-chan struct{}) {
	cancel()
	stopTimer := time.NewTimer(workerStopGraceTimeout)
	defer stopTimer.Stop()
	select {
	case <-workerDone:
	case <-stopTimer.C:
	}
}

func openAIStreamErrorPayload(err error) fiber.Map {
	errType := "server_error"
	errCode := "upstream_error"
	var modelErr *providers.ModelSelectionError
	var rejected *providers.RequestRejectedError
	switch {
	case errors.As(err, &modelErr) && modelErr.Unavailable:
		errType = "service_unavailable"
		errCode = "session_unavailable"
	case errors.As(err, &modelErr):
		errType = "invalid_request_error"
		errCode = "invalid_model"
	case errors.As(err, &rejected) && rejected.IsInvalidRequest():
		errType = "invalid_request_error"
		errCode = "invalid_request"
	case errors.Is(err, context.DeadlineExceeded):
		errType = "timeout_error"
		errCode = "upstream_timeout"
	case errors.Is(err, ErrInvalidToolCall):
		errType = "api_error"
		errCode = "invalid_tool_call"
	default:
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "429") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "too many requests"):
			errType = "rate_limit_error"
			errCode = "rate_limit_exceeded"
		case strings.Contains(msg, "cookie") || strings.Contains(msg, "unauthenticated") || strings.Contains(msg, "401") || strings.Contains(msg, "session"):
			errType = "authentication_error"
			errCode = "session_expired"
		}
	}
	return fiber.Map{
		"error": fiber.Map{
			"message": err.Error(),
			"type":    errType,
			"code":    errCode,
		},
	}
}

func (h *OpenAIController) handleChatCompletionStream(c fiber.Ctx, req dto.ChatCompletionRequest) error {
	keepAlive := h.sseKeepAliveInterval
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	resCh := make(chan chatCompletionResult, 1)
	workerDone := make(chan struct{})

	go func() {
		defer close(workerDone)
		resp, err := h.service.CreateChatCompletion(ctx, req)
		resCh <- chatCompletionResult{response: resp, err: err}
	}()

	// Phase 1: Grace period (or full wait when keep-alive is disabled).
	// Headers have not been flushed yet, so fast upstream errors return real
	// HTTP 4xx/5xx status codes.
	var graceCh <-chan time.Time
	if keepAlive > 0 {
		graceTimer := time.NewTimer(keepAlive)
		defer graceTimer.Stop()
		graceCh = graceTimer.C
	}

	select {
	case res := <-resCh:
		cancel()
		<-workerDone
		if res.err != nil {
			h.logRequestError("CreateChatCompletionStream failed", res.err, req.Model)
			return openAIRequestError(c, res.err)
		}
		setSSEHeaders(c)
		server.SetBodyStreamWriter(c, func(w *bufio.Writer) {
			streamCtx, streamCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer streamCancel()
			h.service.StreamChatCompletionResponse(streamCtx, req, res.response, func(chunk dto.ChatCompletionChunk) bool {
				return utils.SendSSEEvent(w, h.log, chunk)
			})
			_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
			_ = w.Flush()
		})
		return nil

	case <-c.Context().Done():
		waitForWorkerStop(cancel, workerDone)
		return c.Context().Err()

	case <-graceCh:
		// Still generating after the grace period: open the SSE stream,
		// flush HTTP 200 OK + ": keep-alive", and keep pinging every interval.
		// Writing/flushing also detects client disconnects on fasthttp.
		setSSEHeaders(c)
		server.SetBodyStreamWriter(c, func(w *bufio.Writer) {
			defer cancel()

			if err := writeSSEKeepAlive(w); err != nil {
				h.log.Info("SSE client disconnected on initial keep-alive, canceling upstream request",
					zap.String("model", req.Model), zap.Error(err))
				waitForWorkerStop(cancel, workerDone)
				return
			}

			ticker := time.NewTicker(keepAlive)
			defer ticker.Stop()

			var res chatCompletionResult
			for {
				select {
				case res = <-resCh:
					goto done
				case <-ticker.C:
					if err := writeSSEKeepAlive(w); err != nil {
						h.log.Info("SSE client disconnected during keep-alive, canceling upstream request",
							zap.String("model", req.Model), zap.Error(err))
						waitForWorkerStop(cancel, workerDone)
						return
					}
				}
			}

		done:
			<-workerDone
			if res.err != nil {
				h.logRequestError("CreateChatCompletionStream failed after headers flushed", res.err, req.Model)
				utils.SendSSEEvent(w, h.log, openAIStreamErrorPayload(res.err))
				return
			}

			h.service.StreamChatCompletionResponse(ctx, req, res.response, func(chunk dto.ChatCompletionChunk) bool {
				return utils.SendSSEEvent(w, h.log, chunk)
			})
			_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
			_ = w.Flush()
		})
		return nil
	}
}

// HandleImageGenerations accepts image generation requests in OpenAI format
// @Summary Image Generations (OpenAI)
// @Description Generates images from a text prompt.
// @Tags OpenAI
// @Accept json
// @Produce json
// @Param request body dto.ImageGenerationRequest true "Image Generation Request"
// @Success 200 {object} dto.ImageGenerationResponse
// @Failure 400 {object} map[string]interface{}
// @Failure 500 {object} map[string]interface{}
// @Router /openai/v1/images/generations [post]
func (h *OpenAIController) HandleImageGenerations(c fiber.Ctx) error {
	var req dto.ImageGenerationRequest
	if err := c.Bind().Body(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(fmt.Errorf("invalid request body: %w", err), "invalid_request_error"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	response, err := h.service.CreateImageGeneration(ctx, req)
	if err != nil {
		if err.Error() == "prompt is required" || err.Error() == "n must be between 1 and 10" {
			return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
		}
		h.logRequestError("CreateImageGeneration failed", err, req.Model)
		return openAIRequestError(c, err)
	}

	return c.JSON(response)
}

// videoRequestError maps video job errors to OpenAI-style HTTP errors.
func videoRequestError(c fiber.Ctx, err error) error {
	var validationErr *providers.VideoValidationError
	switch {
	case errors.As(err, &validationErr):
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	case errors.Is(err, providers.ErrVideoBusy):
		return c.Status(fiber.StatusTooManyRequests).JSON(utils.ErrorToResponse(err, "rate_limit_error"))
	case errors.Is(err, providers.ErrVideoJobNotFound):
		return c.Status(fiber.StatusNotFound).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	case errors.Is(err, providers.ErrVideoNotReady):
		return c.Status(fiber.StatusConflict).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	}
	return openAIRequestError(c, err)
}

// Read the file before Fiber releases the request. Never pass a file header to the worker.
func videoReference(c fiber.Ctx, req dto.VideoGenerationRequest) (*providers.InputFile, error) {
	invalid := &providers.VideoValidationError{Message: "input_reference must be one multipart PNG or JPEG file (up to 16 megapixels)"}
	if len(req.InputReference) != 0 || c.Request().PostArgs().Has("input_reference") {
		return nil, invalid
	}
	if len(c.Request().Header.MultipartFormBoundary()) == 0 {
		return nil, nil
	}
	form, err := c.MultipartForm()
	if err != nil || len(form.Value["input_reference"]) != 0 {
		return nil, invalid
	}
	if len(form.File) == 0 {
		return nil, nil
	}
	files := form.File["input_reference"]
	if len(form.File) != 1 || len(files) != 1 || files[0].Size > fiber.DefaultBodyLimit {
		return nil, invalid
	}
	file, err := files[0].Open()
	if err != nil {
		return nil, invalid
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, invalid
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg") || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return nil, invalid
	}
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return nil, invalid
	}
	return &providers.InputFile{Name: "reference." + format, MimeType: "image/" + format, Data: data}, nil
}

// HandleCreateVideo starts a video job
// @Summary Create video (OpenAI Videos API)
// @Description Starts an asynchronous video job using Gemini Web's Videos tool. Accepts JSON or multipart/form-data with one optional input_reference PNG or JPEG file. Poll the job, then download its content.
// @Tags OpenAI
// @Accept json
// @Accept mpfd
// @Produce json
// @Param request body dto.VideoGenerationRequest true "Video Generation Request"
// @Success 200 {object} dto.Video
// @Failure 400 {object} map[string]interface{}
// @Failure 429 {object} map[string]interface{}
// @Router /openai/v1/videos [post]
func (h *OpenAIController) HandleCreateVideo(c fiber.Ctx) error {
	var req dto.VideoGenerationRequest
	if err := c.Bind().Body(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(fmt.Errorf("invalid request body: %w", err), "invalid_request_error"))
	}
	reference, err := videoReference(c, req)
	if err != nil {
		return videoRequestError(c, err)
	}
	video, err := h.service.CreateVideo(req, reference)
	if err != nil {
		h.log.Warn("CreateVideo failed", zap.Error(err), zap.String("model", req.Model))
		return videoRequestError(c, err)
	}
	return c.JSON(video)
}

// HandleListVideos lists retained video jobs
// @Summary List videos
// @Tags OpenAI
// @Produce json
// @Success 200 {object} dto.VideoList
// @Router /openai/v1/videos [get]
func (h *OpenAIController) HandleListVideos(c fiber.Ctx) error {
	return c.JSON(h.service.ListVideos())
}

// HandleGetVideo returns a video job
// @Summary Retrieve video
// @Tags OpenAI
// @Produce json
// @Param video_id path string true "Video ID"
// @Success 200 {object} dto.Video
// @Failure 404 {object} map[string]interface{}
// @Router /openai/v1/videos/{video_id} [get]
func (h *OpenAIController) HandleGetVideo(c fiber.Ctx) error {
	video, err := h.service.GetVideo(c.Params("id"))
	if err != nil {
		return videoRequestError(c, err)
	}
	return c.JSON(video)
}

// HandleDeleteVideo discards a finished video job
// @Summary Delete video
// @Tags OpenAI
// @Produce json
// @Param video_id path string true "Video ID"
// @Success 200 {object} dto.VideoDeleted
// @Failure 404 {object} map[string]interface{}
// @Failure 409 {object} map[string]interface{}
// @Router /openai/v1/videos/{video_id} [delete]
func (h *OpenAIController) HandleDeleteVideo(c fiber.Ctx) error {
	deleted, err := h.service.DeleteVideo(c.Params("id"))
	if err != nil {
		return videoRequestError(c, err)
	}
	return c.JSON(deleted)
}

// HandleVideoContent downloads the MP4 of a completed job
// @Summary Download video content
// @Tags OpenAI
// @Produce video/mp4
// @Param video_id path string true "Video ID"
// @Success 200 {file} binary
// @Failure 404 {object} map[string]interface{}
// @Failure 409 {object} map[string]interface{}
// @Router /openai/v1/videos/{video_id}/content [get]
func (h *OpenAIController) HandleVideoContent(c fiber.Ctx) error {
	if variant := c.Query("variant"); variant != "" && variant != "video" {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(fmt.Errorf("variant %q is not available; only video is supported", variant), "invalid_request_error"))
	}
	id := c.Params("id")
	data, mimeType, err := h.service.VideoContent(id)
	if err != nil {
		return videoRequestError(c, err)
	}
	c.Set(fiber.HeaderContentType, mimeType)
	c.Set(fiber.HeaderContentDisposition, `attachment; filename="`+id+`.mp4"`)
	return c.Send(data)
}

// musicRequestError maps music generation errors to OpenAI-style HTTP errors.
func musicRequestError(c fiber.Ctx, err error) error {
	var validationErr *providers.MusicValidationError
	var generationErr *providers.VideoError
	switch {
	case errors.As(err, &validationErr):
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(err, "invalid_request_error"))
	case errors.As(err, &generationErr):
		status := fiber.StatusBadGateway
		switch generationErr.Code {
		case providers.VideoErrorQuota:
			status = fiber.StatusTooManyRequests
		case providers.VideoErrorRefused:
			status = fiber.StatusUnprocessableEntity
		case providers.VideoErrorTimeout:
			status = fiber.StatusGatewayTimeout
		}
		message := generationErr.Message
		if generationErr.ProviderMessage != "" {
			message += " (Gemini: " + generationErr.ProviderMessage + ")"
		}
		return c.Status(status).JSON(fiber.Map{"error": fiber.Map{"message": message, "type": "api_error", "code": generationErr.Code}})
	}
	return openAIRequestError(c, err)
}

// HandleSpeech generates music for the OpenAI audio/speech endpoint
// @Summary Create music (OpenAI audio/speech)
// @Description Generates a music track with Gemini Web's music tool. input is the music prompt; voice "instrumental" or "vocals" selects the vocal mode; length and genre are optional extensions. Returns the audio file.
// @Tags OpenAI
// @Accept json
// @Produce audio/mpeg
// @Param request body dto.SpeechRequest true "Speech (music) request"
// @Success 200 {file} binary
// @Failure 400 {object} map[string]interface{}
// @Failure 502 {object} map[string]interface{}
// @Router /openai/v1/audio/speech [post]
func (h *OpenAIController) HandleSpeech(c fiber.Ctx) error {
	var req dto.SpeechRequest
	if err := c.Bind().Body(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(fmt.Errorf("invalid request body: %w", err), "invalid_request_error"))
	}
	if req.StreamFormat == "sse" {
		return c.Status(fiber.StatusBadRequest).JSON(utils.ErrorToResponse(errors.New("stream_format sse is not supported; music is returned as one audio file"), "invalid_request_error"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	data, mimeType, err := h.service.CreateSpeech(ctx, req)
	if err != nil {
		h.log.Warn("CreateSpeech (music) failed", zap.Error(err), zap.String("model", req.Model))
		return musicRequestError(c, err)
	}
	c.Set(fiber.HeaderContentType, mimeType)
	return c.Send(data)
}

// Register registers the OpenAI routes onto the provided group
func (c *OpenAIController) Register(group fiber.Router) {
	group.Get("/models", c.HandleModels)
	group.Get("/models/:model", c.HandleModel)
	group.Post("/chat/completions", c.HandleChatCompletions)
	group.Post("/images/generations", c.HandleImageGenerations)
	group.Post("/audio/speech", c.HandleSpeech)
	group.Post("/videos", c.HandleCreateVideo)
	group.Get("/videos", c.HandleListVideos)
	group.Get("/videos/:id", c.HandleGetVideo)
	group.Delete("/videos/:id", c.HandleDeleteVideo)
	group.Get("/videos/:id/content", c.HandleVideoContent)
}
