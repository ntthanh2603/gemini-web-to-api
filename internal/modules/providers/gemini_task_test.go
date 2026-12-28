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
		// The first read is still being written, so one extra read is needed.
		{"cut stream", taskTestCut, "saved answer", 1 + taskStableReads, true},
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
					body = taskTestConversation(text)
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

// taskTestConversation is a readConversationCandidates response with one reply.
func taskTestConversation(text string) string {
	turn := []interface{}{[]interface{}{"c_1", "r_1"}, nil, []interface{}{[]interface{}{"A prompt"}},
		[]interface{}{[]interface{}{[]interface{}{"rc_1", []interface{}{text}}}}}
	payload, _ := json.Marshal([]interface{}{[]interface{}{turn}})
	record, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", geminiReadConversationRPC, string(payload)}})
	return ")]}'\n" + string(record)
}

// stubTask answers the Task request with stream and each conversation read with
// the result of read, called with the number of the read.
func stubTask(t *testing.T, stream func(*http.Request) *http.Response, read func(int) *http.Response) {
	t.Helper()
	original, interval, idle := http.DefaultTransport, taskPollInterval, taskIdleTimeout
	t.Cleanup(func() { http.DefaultTransport, taskPollInterval, taskIdleTimeout = original, interval, idle })
	taskPollInterval = time.Millisecond
	reads := 0
	http.DefaultTransport = generationTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/executeSubscription") {
			return stream(r), nil
		}
		reads++
		return read(reads), nil
	})
}

func taskTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func taskTestClient(models []geminiModel) *Client {
	return &Client{at: "test-token", cookieHeader: "__Secure-1PSID=p; SIDCC=old", cachedModels: models, errorReplies: defaultErrorReplies, log: zap.NewNop()}
}

func TestRunTaskDefaultModel(t *testing.T) {
	withDefault := append(generationTestModels(), geminiModel{ModelInfo: ModelInfo{ID: taskDefaultModel}, ModelID: "3333333333333333"})
	for _, tc := range []struct {
		name, model, want string
		models            []geminiModel
	}{
		{"listed", "", taskDefaultModel, withDefault},
		{"not listed", "", "gemini-flash", generationTestModels()},
		{"named but not listed", taskDefaultModel, "", generationTestModels()},
		{"no models", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubTask(t, func(*http.Request) *http.Response { return taskTestResponse(http.StatusOK, taskTestStream) }, nil)
			got, err := taskTestClient(tc.models).RunTask(context.Background(), tc.model, "A prompt")
			if tc.want == "" {
				var modelErr *ModelSelectionError
				if !errors.As(err, &modelErr) || modelErr.Unavailable != (tc.models == nil) {
					t.Fatalf("want a model selection error, got %v", err)
				}
				return
			}
			if err != nil || got.Model != tc.want {
				t.Fatalf("got %+v, %v; want model %s", got, err, tc.want)
			}
		})
	}
}

// stalledBody sends data once and then blocks until the request is cancelled.
type stalledBody struct {
	io.Reader
	ctx context.Context
}

func (b stalledBody) Read(p []byte) (int, error) {
	if n, _ := b.Reader.Read(p); n > 0 {
		return n, nil
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestRunTaskRecoversStalledStream(t *testing.T) {
	stubTask(t, func(r *http.Request) *http.Response {
		response := taskTestResponse(http.StatusOK, "")
		response.Body = io.NopCloser(stalledBody{strings.NewReader(taskTestCut), r.Context()})
		return response
	}, func(n int) *http.Response {
		// A failed read must not end the wait.
		if n == 2 {
			return taskTestResponse(http.StatusInternalServerError, "")
		}
		return taskTestResponse(http.StatusOK, taskTestConversation("saved [cite_start]answer[cite: 1]."))
	})
	taskIdleTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := taskTestClient(generationTestModels()).RunTask(ctx, "", "A prompt")
	if err != nil || !got.Recovered || got.Text != "saved answer." {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestRunTaskErrorReplyAndCookies(t *testing.T) {
	stubTask(t, func(*http.Request) *http.Response {
		response := taskTestResponse(http.StatusOK, strings.Replace(taskTestStream, "partial done", "Something went wrong.", 1))
		response.Header.Add("Set-Cookie", "SIDCC=new")
		return response
	}, nil)
	client := taskTestClient(generationTestModels())
	client.cookies = &CookieStore{}
	if _, err := client.RunTask(context.Background(), "", "A prompt"); !errors.Is(err, errGeminiErrorReply) {
		t.Fatalf("a canned error reply must be an error, got %v", err)
	}
	if !strings.Contains(client.cookieHeader, "SIDCC=new") {
		t.Fatalf("refreshed cookie was not adopted: %s", client.cookieHeader)
	}
}
