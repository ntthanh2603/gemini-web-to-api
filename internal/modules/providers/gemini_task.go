package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"gemini-web-to-api/internal/commons/utils"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Task mode (Gemini web's agent mode) is a GraphQL subscription, separate from
// the StreamGenerate call that chat uses.
const (
	taskEndpoint = "https://gemini.google.com/_/BardChatUi/graphql/schemas/GEMINI_WEB_GRAPHQL/executeSubscription"
	// taskQuerySignature identifies the persisted query. Google may change it
	// with a web release; GEMINI_TASK_QUERY_SIGNATURE overrides it.
	taskQuerySignature = "2/WlDwdNFhy/DgMRKj1eT1RjHBBNKQqOyl7NHSLhXlbuU="
	// taskDefaultModel is used when the request names no model. Accounts that do
	// not list it use the same default model as chat.
	taskDefaultModel = "gemini-deeper-analysis"
	// taskStableReads is how many reads in a row must return the same text
	// before a saved answer counts as finished. An agent can pause between
	// steps, so with taskPollInterval the text must stay the same for a minute.
	taskStableReads = 5
)

// TaskResult is the finished answer of one Task.
type TaskResult struct {
	Text           string
	ConversationID string
	Model          string
	// Recovered is true when the stream was cut and the answer was read from
	// the saved conversation instead.
	Recovered bool
	// AnsweredBy is the model name Gemini reports. It can differ from the
	// requested model: at the usage limit Gemini switches to a weaker model
	// without an error. Empty when the stream was cut before the name arrived.
	AnsweredBy string
}

// errTaskStreamCut means the connection closed before the answer was complete.
// Gemini keeps working on the Task: streams were cut after 270 seconds while
// the answer arrived later in the conversation.
var errTaskStreamCut = errors.New("task stream was cut")

var (
	taskPollInterval = 15 * time.Second
	// taskIdleTimeout ends a stream that stays open without sending data, so
	// that the answer is read from the conversation instead.
	taskIdleTimeout = 2 * time.Minute
)

// taskIdleReader postpones timer each time data arrives.
type taskIdleReader struct {
	io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r taskIdleReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

// waitForTaskAnswer reads the conversation until taskStableReads reads in a row
// return the same text, so that an answer that is still being written is not
// returned.
func (c *Client) waitForTaskAnswer(ctx context.Context, session *geminiSession, conversationID string, interval time.Duration) (*TaskResult, error) {
	result := &TaskResult{ConversationID: conversationID, Recovered: true}
	previous, same := "", 0
	for {
		// A failed read is tried again: the Task may not be saved yet.
		_, text, readErr := c.readConversationCandidates(ctx, session, conversationID)
		switch {
		case readErr != nil:
			c.log.Warn("Task status poll failed", zap.String("conversation_id", conversationID), zap.Error(readErr))
		case text == "" || text != previous:
			previous, same = text, 1
		default:
			same++
		}
		if previous != "" && same >= taskStableReads {
			result.Text = previous
			return result, nil
		}
		select {
		case <-ctx.Done():
			return result, fmt.Errorf("no answer in conversation %q (last read error: %v): %w", conversationID, readErr, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// RunTask starts a new Task with a text prompt and waits for its answer.
func (c *Client) RunTask(ctx context.Context, model, prompt string) (*TaskResult, error) {
	useDefault := strings.TrimSpace(model) == ""
	if useDefault {
		model = taskDefaultModel
	}
	c.mu.RLock()
	selected, modelErr := resolveGeminiModel(model, c.cachedModels)
	if modelErr != nil && useDefault {
		selected, modelErr = resolveGeminiModel("", c.cachedModels)
	}
	at, cookie, buildLabel, language, authUser := c.at, c.cookieHeader, c.buildLabel, c.language, c.authUser
	session := c.sessionLocked()
	c.mu.RUnlock()
	if at == "" {
		return nil, errors.New("client not initialized")
	}
	if modelErr != nil {
		return nil, modelErr
	}
	if language == "" {
		language = "en"
	}

	body, err := buildTaskBody(prompt, language, selected.ModelID, uuid.NewString(), uuid.NewString())
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(taskIdleTimeout, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, geminiAccountURL(taskEndpoint, authUser), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, value := range DefaultHeaders {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Framework-Xsrf-Token", at)
	req.Header.Set("X-Goog-Ext-525001261-Bin", taskModeHeader(selected.ModelID, language, buildLabel, strings.ToUpper(uuid.NewString())))
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("task request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("task request failed with status %d: %s", resp.StatusCode, snippet)
	}
	// Keep the cookies Google refreshes on every answer, as chat does.
	c.adoptResponseCookies(cookie, resp.Cookies())
	result, err := readTaskStream(taskIdleReader{Reader: resp.Body, timer: idle, timeout: taskIdleTimeout})
	if errors.Is(err, errTaskStreamCut) && result.ConversationID != "" {
		cancel()
		c.log.Info("Task stream was cut; reading the answer from the conversation",
			zap.String("conversation_id", result.ConversationID), zap.Error(err))
		answeredBy := result.AnsweredBy
		result, err = c.waitForTaskAnswer(ctx, &session, result.ConversationID, taskPollInterval)
		result.AnsweredBy = answeredBy
	}
	if err != nil {
		return nil, err
	}
	if isErrorReply(result.Text, c.errorReplies) {
		return nil, fmt.Errorf("%w in conversation %q: %q", errGeminiErrorReply, result.ConversationID, strings.TrimSpace(result.Text))
	}
	result.Text = utils.StripCitationArtifacts(result.Text)
	result.Model = selected.ID
	return result, nil
}

func buildTaskBody(prompt, language, modeID, documentID, attemptID string) ([]byte, error) {
	turn, err := json.Marshal([]string{"document-" + documentID, "attempt", attemptID, "1"})
	if err != nil {
		return nil, err
	}
	turnID := "client:chat:" + string(turn)
	signature := strings.TrimSpace(os.Getenv("GEMINI_TASK_QUERY_SIGNATURE"))
	if signature == "" {
		signature = taskQuerySignature
	}
	type object = map[string]any
	return json.Marshal(object{
		"querySignature": signature,
		"variables": object{
			"input": object{
				"request": object{
					"interfaceLocale":         object{"languageCode": language},
					"enableTokenStreaming":    true,
					"clientCapabilities":      []string{"AST", "SIMPLIFIED_CONVERSATION_TURN_CONTRACT", "MULTI_MODE_PICKER"},
					"requestedModeId":         modeID,
					"requestedModeCategory":   "MODE_CATEGORY_PRO",
					"requestedThinkingLevel":  "THINKING_LEVEL_STANDARD",
					"query":                   object{"text": prompt, "isZeroStatePrompt": false},
					"identifiers":             object{},
					"isAgentChat":             true,
					"userSelectedFeatureMode": "FEATURE_MODE_REMY",
					"clientTurnId":            turnID,
				},
				"clientTurnId": turnID,
			},
			"isAgentDirectMessage":       false,
			"includeClientMutatingOps":   false,
			"includeTurnDebugInfo":       false,
			"includeDebugResponseProtos": false,
		},
	})
}

// taskModeHeader builds the protobuf header the web app sends with a Task. A
// request without it gets no answer. Field numbers follow a recorded request.
func taskModeHeader(modeID, language, buildLabel, sessionID string) string {
	number := func(b []byte, field int, v uint64) []byte {
		b = binary.AppendUvarint(b, uint64(field)<<3)
		return binary.AppendUvarint(b, v)
	}
	data := func(b []byte, field int, v []byte) []byte {
		b = binary.AppendUvarint(b, uint64(field)<<3|2)
		b = binary.AppendUvarint(b, uint64(len(v)))
		return append(b, v...)
	}
	var h []byte
	h = number(h, 1, 1)
	h = data(h, 5, []byte(modeID))
	h = data(h, 7, []byte(language))
	h = number(h, 8, 0)
	h = data(h, 9, []byte{4, 8, 38, 6, 33, 19, 50, 41, 22, 16, 20, 5})
	h = number(h, 12, 2)
	h = number(h, 15, 3)
	h = number(h, 16, 1)
	h = data(h, 17, []byte(sessionID))
	h = data(h, 18, data(data(nil, 1, []byte(buildLabel)), 5, number(nil, 1, 3)))
	h = data(h, 28, []byte("UTC"))
	h = data(h, 29, number(number(nil, 1, 1), 5, 1))
	return base64.StdEncoding.EncodeToString(h)
}

type taskChunk struct {
	Data struct {
		Generate *struct {
			Phase          string          `json:"phase"`
			ConversationID string          `json:"conversationId"`
			Error          json.RawMessage `json:"error"`
			Turn           *struct {
				Response *struct {
					ModelAttributionName string `json:"modelAttributionName"`
					ModelResponses       []struct {
						TextResponse *struct {
							Text string `json:"text"`
						} `json:"textResponse"`
					} `json:"modelResponses"`
				} `json:"response"`
			} `json:"turn"`
		} `json:"generate"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// readTaskStream reads the response, a JSON array sent one element at a time,
// until the COMPLETED phase. Each element repeats the answer so far.
func readTaskStream(r io.Reader) (*TaskResult, error) {
	dec := json.NewDecoder(r)
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return nil, fmt.Errorf("unexpected task response: %v", err)
	}
	result := &TaskResult{}
	for dec.More() {
		var chunk taskChunk
		if err := dec.Decode(&chunk); err != nil {
			return result, fmt.Errorf("%w in conversation %q: %v", errTaskStreamCut, result.ConversationID, err)
		}
		if len(chunk.Errors) > 0 {
			return result, fmt.Errorf("task error: %s", chunk.Errors[0].Message)
		}
		g := chunk.Data.Generate
		if g == nil {
			continue
		}
		if len(g.Error) > 0 && string(g.Error) != "null" {
			return result, fmt.Errorf("task error: %s", g.Error)
		}
		if g.ConversationID != "" {
			result.ConversationID = g.ConversationID
		}
		if g.Turn != nil && g.Turn.Response != nil {
			if name := g.Turn.Response.ModelAttributionName; name != "" {
				result.AnsweredBy = name
			}
			var parts []string
			for _, m := range g.Turn.Response.ModelResponses {
				if m.TextResponse != nil && m.TextResponse.Text != "" {
					parts = append(parts, m.TextResponse.Text)
				}
			}
			if len(parts) > 0 {
				result.Text = strings.Join(parts, "\n\n")
			}
		}
		if g.Phase == "COMPLETED" {
			if result.Text == "" {
				return result, fmt.Errorf("task completed without text in conversation %q", result.ConversationID)
			}
			return result, nil
		}
	}
	return result, fmt.Errorf("%w before completion in conversation %q", errTaskStreamCut, result.ConversationID)
}
