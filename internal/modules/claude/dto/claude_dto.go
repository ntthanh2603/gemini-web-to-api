package dto

import (
	"encoding/json"
	"strings"

	models "gemini-web-to-api/internal/commons/models"
)

// MessageRequest represents the specialized Claude request body
type MessageRequest struct {
	Model     string           			`json:"model"`
	MaxTokens int              			`json:"max_tokens"`
	Messages  []models.Message 			`json:"messages"`
	System    AnthropicSystemContent    `json:"system,omitempty"`
	Stream    bool             			`json:"stream,omitempty"`
	Tools     []Tool           			`json:"tools,omitempty"`
	ToolChoice *ToolChoice     			`json:"tool_choice,omitempty"`
}

// Tool represents a tool available to the model
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema" swagignore:"true"` // @SchemaType object
}

// ToolChoice represents how the model should use tools
type ToolChoice struct {
	Type string `json:"type"` // "auto", "any", "tool"
	Name string `json:"name,omitempty"`
}

// MessageResponse represents the non-streaming response body
type MessageResponse struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"` // "message"
	Role       string          `json:"role"` // "assistant"
	Model      string          `json:"model"`
	Content    []ConfigContent `json:"content"`
	StopReason string          `json:"stop_reason"`
	Usage      Usage           `json:"usage"`
	// Canvases lists files written by Gemini's Canvas tool ("-canvas" models).
	Canvases []models.CanvasFile `json:"canvases,omitempty"`
}

// Usage represents Anthropic token usage
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// ConfigContent represents the content block in a response
type ConfigContent struct {
	Type     string                 `json:"type"` // "text", "tool_use", "thinking"
	Text     string                 `json:"text,omitempty"`
	Thinking string                 `json:"thinking,omitempty"`
	ID       string                 `json:"id,omitempty"`    // for tool_use
	Name     string                 `json:"name,omitempty"`  // for tool_use
	Input    map[string]interface{} `json:"input,omitempty"` // for tool_use
}

// MarshalJSON writes the fields a client needs from every block of its type,
// even when they are empty: a text block has "text", a thinking block has
// "thinking" and a tool_use block has an "input" object. Anthropic clients read
// them unconditionally, and omitempty alone would drop them.
func (c ConfigContent) MarshalJSON() ([]byte, error) {
	type plain ConfigContent
	switch c.Type {
	case "text":
		return json.Marshal(struct {
			plain
			Text string `json:"text"`
		}{plain(c), c.Text})
	case "thinking":
		return json.Marshal(struct {
			plain
			Thinking string `json:"thinking"`
		}{plain(c), c.Thinking})
	case "tool_use":
		if c.Input == nil {
			c.Input = map[string]interface{}{}
		}
		return json.Marshal(struct {
			plain
			Input map[string]interface{} `json:"input"`
		}{plain(c), c.Input})
	}
	return json.Marshal(plain(c))
}

// StreamEvent represents a streaming event
type StreamEvent struct {
	Type         string           `json:"type"`                    // e.g. message_start, content_block_delta
	Message      *MessageResponse `json:"message,omitempty"`       // present in message_start
	Index        int              `json:"index,omitempty"`         // present in content_block_start/delta
	ContentBlock *ConfigContent   `json:"content_block,omitempty"` // present in content_block_start
	DeltaField   *models.Delta    `json:"delta,omitempty"`         // present in content_block_delta
	StopReason   string           `json:"stop_reason,omitempty"`   // present in message_stop
	UsageField   *Usage           `json:"usage,omitempty"`         // present in message_delta
	Error        *Error           `json:"error,omitempty"`         // present in error event
}

// MarshalJSON always writes "index" on content_block_* events. The field is
// omitempty so the other events leave it out, which would also drop the index
// of the first block (0) and break clients that key their snapshot on it.
func (e StreamEvent) MarshalJSON() ([]byte, error) {
	type plain StreamEvent
	if strings.HasPrefix(e.Type, "content_block_") {
		return json.Marshal(struct {
			plain
			Index int `json:"index"`
		}{plain(e), e.Index})
	}
	return json.Marshal(plain(e))
}

type Error struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
