package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

const taskTestStream = `[{"data":{"generate":{"phase":"ROUTED","conversationId":"c_1","error":null}}}
,{"data":{"generate":{"phase":"STREAMING","turn":{"response":{"modelResponses":[{"textResponse":{"text":"par"}}]}}}}}
,{"data":{"generate":{"phase":"COMPLETED","turn":{"response":{"modelAttributionName":"Neon","modelResponses":[{"textResponse":{"text":"partial done"}}]}}}}}]`

// taskTestCut is the start of taskTestStream, as left by a dropped connection.
var taskTestCut = taskTestStream[:strings.Index(taskTestStream, `,{"data":{"generate":{"phase":"COMPLETED"`)]

func TestReadTaskStream(t *testing.T) {
	got, err := readTaskStream(strings.NewReader(taskTestStream))
	if err != nil || got.Text != "partial done" || got.AnsweredBy != "Neon" || got.ConversationID != "c_1" {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, cut := range []string{taskTestCut, taskTestCut + "]"} {
		if got, err := readTaskStream(strings.NewReader(cut)); !errors.Is(err, errTaskStreamCut) || got.ConversationID != "c_1" {
			t.Fatalf("an unfinished stream must be reported as cut, with its conversation: %+v, %v", got, err)
		}
	}
	if _, err := readTaskStream(strings.NewReader(`[{"errors":[{"message":"denied"}]}]`)); err == nil || errors.Is(err, errTaskStreamCut) {
		t.Fatalf("a reported error must not be read as a cut: %v", err)
	}
}

func TestTaskModeHeader(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(taskModeHeader("e6fa609c3fa255c0", "en", "label", "ID"))
	if err != nil || !strings.Contains(string(raw), "*\x10e6fa609c3fa255c0:\x02en") {
		t.Fatalf("unexpected header %q, %v", raw, err)
	}
}

func TestRunTask(t *testing.T) {
	original, interval := http.DefaultTransport, taskPollInterval
	t.Cleanup(func() { http.DefaultTransport, taskPollInterval = original, interval })
	taskPollInterval = time.Millisecond

	for _, tc := range []struct {
		name, stream, wantText string
		wantReads              int
		wantRecovered          bool
	}{
		{"complete stream", taskTestStream, "partial done", 0, false},
		// The first read is still being written, so three reads are needed.
		{"cut stream", taskTestCut, "saved answer", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			http.DefaultTransport = generationTestTransport(func(r *http.Request) (*http.Response, error) {
				body := tc.stream
				switch {
				case strings.HasSuffix(r.URL.Path, "/executeSubscription"):
					if !strings.HasPrefix(r.URL.Path, "/u/2/") {
						t.Errorf("the request must select the account slot: %s", r.URL.Path)
					}
					if r.Header.Get("X-Framework-Xsrf-Token") != "test-token" || r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("unexpected headers %v", r.Header)
					}
					sent, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(sent), `"text":"A prompt"`) {
						t.Errorf("prompt missing from %s", sent)
					}
				case strings.Contains(r.URL.Path, "batchexecute"):
					reads++
					text := "saved answer"
					if reads == 1 {
						text = "saved"
					}
					turn := []interface{}{[]interface{}{"c_1", "r_1"}, nil, []interface{}{[]interface{}{"A prompt"}},
						[]interface{}{[]interface{}{[]interface{}{"rc_1", []interface{}{text}}}}}
					payload, _ := json.Marshal([]interface{}{[]interface{}{turn}})
					record, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", geminiReadConversationRPC, string(payload)}})
					body = ")]}'\n" + string(record)
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			client := &Client{at: "test-token", cookieHeader: "c", cachedModels: generationTestModels(), language: "en", authUser: "2", log: zap.NewNop()}
			got, err := client.RunTask(context.Background(), "gemini-pro", "A prompt")
			if err != nil {
				t.Fatal(err)
			}
			if got.Text != tc.wantText || got.Recovered != tc.wantRecovered || reads != tc.wantReads || got.ConversationID != "c_1" {
				t.Fatalf("reads=%d result=%+v", reads, got)
			}
		})
	}
}
