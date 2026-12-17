package claude

import (
	"bytes"
	"bufio"
	"context"
	"encoding/json"
	"strings"
	"testing"

	common "gemini-web-to-api/internal/commons/utils"
	"gemini-web-to-api/internal/modules/claude/dto"

	"go.uber.org/zap"
)

func TestParseToolBridgeOutput(t *testing.T) {
	service := &ClaudeService{log: zap.NewNop()}
	req := dto.MessageRequest{}

	t.Run("extracts tool_use from fenced json", func(t *testing.T) {
		input := "```json\n{\"status\":\"tool_use\",\"tool_calls\":[{\"id\":\"tool_1\",\"name\":\"calculator\",\"input\":{\"expr\":\"2+2\"}}]}\n```"
		uses, content := service.parseToolBridgeOutput(req, input)
		if len(uses) != 1 {
			t.Fatalf("expected 1 tool use, got %d", len(uses))
		}
		if uses[0].Name != "calculator" || uses[0].ID != "tool_1" {
			t.Errorf("unexpected tool use: %+v", uses[0])
		}
		if content != "" {
			t.Errorf("expected empty content, got %q", content)
		}
	})

	t.Run("extracts tool_use with surrounding commentary", func(t *testing.T) {
		input := "Sure, I can calculate that for you!\n{\"status\":\"tool_use\",\"tool_calls\":[{\"name\":\"calculator\",\"input\":{\"expr\":\"10*5\"}}]}\nHope this helps!"
		uses, _ := service.parseToolBridgeOutput(req, input)
		if len(uses) != 1 {
			t.Fatalf("expected 1 tool use, got %d", len(uses))
		}
		if uses[0].Name != "calculator" {
			t.Errorf("unexpected tool use name: %q", uses[0].Name)
		}
		if !strings.HasPrefix(uses[0].ID, "toolu_") {
			t.Errorf("expected generated tool ID starting with toolu_, got %q", uses[0].ID)
		}
	})

	t.Run("falls back to raw text if not tool call", func(t *testing.T) {
		input := "Just a normal conversational answer."
		uses, content := service.parseToolBridgeOutput(req, input)
		if len(uses) != 0 {
			t.Errorf("expected 0 tool uses, got %d", len(uses))
		}
		if content != input {
			t.Errorf("got content=%q, want=%q", content, input)
		}
	})
}

func TestClaudeSSEChunkFormat(t *testing.T) {
	var buf bytes.Buffer
	writer := bufio.NewWriter(&buf)
	log := zap.NewNop()

	ev := dto.StreamEvent{
		Type: "content_block_delta",
		Index: 0,
	}

	err := common.SendSSEChunk(writer, log, ev.Type, ev)
	if err != nil {
		t.Fatalf("SendSSEChunk failed: %v", err)
	}

	result := buf.String()
	if !strings.HasPrefix(result, "event: content_block_delta\n") {
		t.Errorf("expected event: content_block_delta header, got: %s", result)
	}
	if !strings.Contains(result, "data: {") {
		t.Errorf("expected data payload, got: %s", result)
	}
	if !strings.HasSuffix(result, "\n\n") {
		t.Errorf("expected trailing double newline, got: %q", result)
	}
}

// The Anthropic Python SDK (2.22.0) failed on the stream of a text block
// followed by a tool call with "'NoneType' object has no attribute 'append'":
// message_start carried "content": null, and the first block had no "index".
func TestStreamMessageMatchesAnthropicWireFormat(t *testing.T) {
	service := &ClaudeService{log: zap.NewNop()}
	response := &dto.MessageResponse{
		ID:         "msg_1",
		Type:       "message",
		Role:       "assistant",
		Model:      "gemini",
		StopReason: "tool_use",
		Content: []dto.ConfigContent{
			{Type: "text", Text: "hi"},
			{Type: "tool_use", ID: "toolu_1", Name: "list_files"},
		},
	}

	var buf bytes.Buffer
	writer := bufio.NewWriter(&buf)
	err := service.streamMessage(context.Background(), response, func(ev dto.StreamEvent) bool {
		return common.SendSSEChunk(writer, zap.NewNop(), ev.Type, ev) == nil
	})
	if err != nil {
		t.Fatalf("streamMessage failed: %v", err)
	}

	var events []map[string]json.RawMessage
	for _, line := range strings.Split(buf.String(), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			t.Fatalf("invalid event JSON %q: %v", payload, err)
		}
		events = append(events, ev)
	}

	var gotIndexes []string
	for _, ev := range events {
		var typ string
		_ = json.Unmarshal(ev["type"], &typ)
		switch {
		case typ == "message_start":
			var msg struct {
				Content []json.RawMessage `json:"content"`
			}
			_ = json.Unmarshal(ev["message"], &msg)
			if msg.Content == nil {
				t.Errorf("message_start content must be an empty list, got %s", ev["message"])
			}
		case strings.HasPrefix(typ, "content_block_"):
			index, ok := ev["index"]
			if !ok {
				t.Errorf("%s event has no index: %v", typ, ev)
			}
			gotIndexes = append(gotIndexes, typ+":"+string(index))
		case typ == "message_delta" || typ == "message_stop":
			if _, ok := ev["index"]; ok {
				t.Errorf("%s event must not have an index", typ)
			}
		}
	}
	wantIndexes := []string{
		"content_block_start:0", "content_block_delta:0", "content_block_stop:0",
		"content_block_start:1", "content_block_delta:1", "content_block_stop:1",
	}
	if strings.Join(gotIndexes, " ") != strings.Join(wantIndexes, " ") {
		t.Errorf("block indexes = %v, want %v", gotIndexes, wantIndexes)
	}

	// A tool call without arguments still streams an input object
	if !strings.Contains(buf.String(), `"partial_json":"{}"`) {
		t.Errorf("expected an empty input object for the tool call, got: %s", buf.String())
	}
}

func TestConfigContentKeepsEmptyRequiredFields(t *testing.T) {
	cases := []struct {
		name    string
		content dto.ConfigContent
		want    string
	}{
		{"empty text block", dto.ConfigContent{Type: "text"}, `{"type":"text","text":""}`},
		{"tool call without input", dto.ConfigContent{Type: "tool_use", ID: "toolu_1", Name: "list_files"},
			`{"type":"tool_use","id":"toolu_1","name":"list_files","input":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.content)
			if err != nil {
				t.Fatalf("Marshal failed: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}
