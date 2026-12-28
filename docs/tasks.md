# Task mode

Gemini Web's **Task** mode runs a prompt as an agent instead of a chat turn, and
may work on it for several minutes. The official SDKs have no matching call, so
the bridge offers its own endpoint:

```bash
curl -X POST http://localhost:4981/gemini/v1beta/tasks \
  -H "Content-Type: application/json" \
  -d '{"prompt": "What is 17 * 23? Reply with the number only."}'
```

```json
{
  "text": "391",
  "conversation_id": "c_0123456789abcdef",
  "model": "gemini-deeper-analysis",
  "answered_by": "Neon",
  "recovered": false
}
```

| Request field | Meaning                                                                      |
| ------------- | ---------------------------------------------------------------------------- |
| `prompt`      | Text of the Task (required)                                                  |
| `model`       | A model from `/gemini/v1beta/models`; default `gemini-deeper-analysis`, or the account's default model (e.g. `gemini-auto`) when it does not list that one |

The request returns when the Task is finished, so give the client a long timeout
(the server waits up to 30 minutes). The concurrency cap and pacing apply as for
every other inference request.

## Check which model answered

`answered_by` is the model name Gemini reports. When the account reaches its
usage limit, Gemini can answer with a weaker model and send no error, so compare
this field if the model matters to you. It is left out when the stream was cut
before Gemini named the model.

## Long Tasks

The response stream was cut about 270 seconds after it opened in our tests, while
Gemini kept working. The server then reads the saved conversation every 15
seconds, and returns the answer once its text has not changed for a minute. It
does the same when the stream stays open but sends nothing for two minutes. Such
an answer has `"recovered": true`.

The saved conversation does not tell the server that a Task is finished. If
Gemini pauses for more than a minute between steps, a recovered answer can be
incomplete: open the conversation in Gemini Web to check it.

## Limitations

- Text prompts only; files and images are not supported.
- No streaming, and each request starts a new conversation.
- The Task stays in the account's Gemini history: `GEMINI_TEMPORARY` has no effect.
- The request uses a persisted GraphQL query whose signature can change with a
  Gemini Web release. Set `GEMINI_TASK_QUERY_SIGNATURE` to use a newer one
  without a rebuild (browser DevTools → Network → `executeSubscription` →
  `querySignature` in the request body).
