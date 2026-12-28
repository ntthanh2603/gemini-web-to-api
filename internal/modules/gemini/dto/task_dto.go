package dto

// TaskRequest represents a Gemini Web Task (agent mode) request
type TaskRequest struct {
	// Prompt is the text of the Task
	Prompt string `json:"prompt"`
	// Model to use (optional, defaults to "gemini-deeper-analysis", or to the
	// account's default model when it does not list that one)
	Model string `json:"model,omitempty"`
}

// TaskResponse represents a finished Task
type TaskResponse struct {
	// Text is the final answer
	Text string `json:"text"`
	// ConversationID of the Task in the Gemini account
	ConversationID string `json:"conversation_id"`
	// Model that was requested
	Model string `json:"model"`
	// AnsweredBy is the model name Gemini reports for the answer. Empty when
	// the stream was cut before Gemini named the model
	AnsweredBy string `json:"answered_by,omitempty"`
	// Recovered is true when the stream was cut and the answer was read from
	// the saved conversation
	Recovered bool `json:"recovered"`
}
