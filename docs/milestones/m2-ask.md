# M2: `iona ask`

## Goal

Ask the model one question and print the answer as it streams in, paid for by the user's ChatGPT plan. Nothing is stored. This milestone builds the model layer that the durable harness (M3) will sit on, the way pi's `durable` sits on `pi-ai`. The model layer is a core package and the CLI only drives it ([ADR-0001](../adr/0001-core-is-a-library.md)).

In this milestone a run has exactly one turn, because there are no tools yet.

## Done when

1. `iona models` prints one model slug per line. The slugs are the models the signed-in account can use: `GET /v1/models`, keeping entries whose `visibility` is `"list"`.
2. `iona ask "What is the capital of France?"` prints the answer as the text streams in, ends it with a newline, and exits 0.
3. `iona ask --model <slug> "..."` uses that model. Without `--model`, a default slug fixed in the code is used.
4. When signed out, both commands print `not signed in; run iona login` and exit 1.
5. Ctrl-C during an answer stops the request, keeps the text already printed, reports the stop as aborted, and exits non-zero.
6. A failed request prints its HTTP status, its error code and its request ID when the server sends them, and exits 1. When plan usage has run out (`subscription_sharing_usage_limit_exceeded`), the message links to `https://chatgpt.com/settings/usage`.
7. A test runs the model client against a fake server that streams real Responses events. It covers a completed answer, a stream that breaks mid-answer, `response.failed`, and `response.incomplete`. The test needs no network access and no sign-in.

## Shape

- **Iona's own types.** The model client takes and returns Iona's own message types. Responses API JSON never leaves the client. A message has a role (user or assistant) and content parts. M2 needs one part, text. Thinking and tool-call parts come in later milestones. Provider data that must go back to OpenAI unchanged travels in an opaque field on the part, as pi does with `textSignature` and `thinkingSignature` ([ADR-0002](../adr/0002-own-message-types.md)).
- **An assistant message says which model produced it.** Opaque data means something only to the model that wrote it. M2's text goes back to any model, as pi does, but the thinking and tool-call parts of M4 and M5 must not. Recording the model now means M3 stores it from the first message.
- **The answer always comes back.** The stream yields text deltas as they arrive. It always ends with the assistant message, holding the text received so far and a stop reason: `stop`, `error` or `aborted`. A failure therefore never loses the partial answer, and M3 can store it as it is. Only `response.completed` counts as `stop`. A broken stream, `response.failed` and `response.incomplete` are all `error`.
- **Every request** goes to `POST https://api.openai.com/v1/responses` with `Authorization: Bearer` set to a token from `auth.Store.AccessToken`. It sets `store: false` and `stream: true`, and it sends the whole history in `input`. It never sends `previous_response_id` or any field that OpenAI's plan-usage docs say to omit.
- **No retries.** A failure ends the run. Retrying belongs to the durable layer (M3), where a retry can be recorded. pi works the same way.

## Out of scope

- Storing anything: conversations, messages or partial answers (M3)
- More than one turn, and follow-up questions in the same conversation
- Tools (M4) and the agent loop (M5)
- Showing or replaying reasoning, images or file input
- Retries and backoff
- A config file, a system prompt flag, and usage or cost reporting

## Open questions (decided while implementing)

- The Go shape of the stream: an `iter.Seq2`, a callback, or a channel. Settle it with `/architect` before writing the client.
- The default model slug. Pick it from the output of `iona models` once that command works.
- The package name for the model layer (`internal/model`, `internal/llm`, ...).
- The exit code for an aborted answer (1, or 130 as shells use for SIGINT).

## Source

OpenAI, "Sign in with ChatGPT" for open-source apps: [models and inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference), [errors and recovery](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery).
