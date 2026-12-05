# durable-agent

durable-agent is a Go library for running an LLM agent that survives a crash. It writes every input, every piece of the model's answer and every tool call to SQLite before it shows them. When the process dies in the middle of an answer, the next run picks up from the last stored step. The design follows [pi durable](https://github.com/earendil-works/pi/tree/main/packages/durable), written again in Go. The `durable-agent` command is an example frontend that talks to ChatGPT models through a ChatGPT subscription.

The project is experimental and no longer developed.

**Killed with `kill -9` after 39 lines:**

```console
$ durable-agent ask "Write the numbers from 1 to 300, one per line, nothing else."
conversation 36307b4a9b976d4738c39c28f044fd1b
1
2
...
39
```

**Resumed:**

```console
$ durable-agent show 36307b4a9b976d4738c39c28f044fd1b
user: Write the numbers from 1 to 300, one per line, nothing else.
assistant (gpt-6.1-sol): unfinished; run durable-agent resume 36307b4a9b976d4738c39c28f044fd1b
$ durable-agent resume 36307b4a9b976d4738c39c28f044fd1b
conversation 36307b4a9b976d4738c39c28f044fd1b
retrying: attempt 2
1
...
300
```

## How it works

1. Each piece of text is its own SQLite commit, made before the caller sees it. A crash loses nothing the user has read ([ADR-0003](docs/adr/0003-conversations-in-sqlite.md)).
2. A process holds a `flock` on the conversation it runs. A free lock on an unfinished attempt means its process died ([ADR-0004](docs/adr/0004-one-process-per-conversation-through-flock.md)).
3. A crash counts as a failed attempt. A turn gets 5 attempts, and the wait before the next one is stored, so a restart waits only for the time left. Ctrl-C ends the run, and nothing retries it ([ADR-0005](docs/adr/0005-a-crash-is-retried-ctrl-c-is-not.md)).
4. A tool call is stored before the tool runs. After a crash, the call runs again only if the tool is replay-safe. `read` is. `bash`, `write` and `edit` are not, so the model gets an error result that says the call may have half run ([ADR-0006](docs/adr/0006-a-cut-off-tool-call-runs-again-only-when-replay-safe.md)).
5. An input sent again with the same key is stored once, so a frontend that crashed after sending can send again ([ADR-0009](docs/adr/0009-an-input-sent-again-with-the-same-key-is-stored-once.md)).

## Installation

durable-agent needs Go 1.27.3 or newer.

```bash
go install github.com/avienor/durable-agent/cmd/durable-agent@latest
```

## Usage

```bash
durable-agent login                 # sign in with your ChatGPT account in the browser
durable-agent chat                  # start a conversation
durable-agent ask "..."             # ask one question; -c <id> continues a conversation
durable-agent show <id>             # print a conversation
durable-agent resume <id>           # finish a run a crash cut off
```

`durable-agent models` lists the models, and `-model` and `-effort` pick one and its reasoning effort. Conversations live in `~/.durable-agent`, or in `$DURABLE_AGENT_HOME` when it is set.

## As a library

The `durable` package needs a `Model`, which is one method:

```go
type Model interface {
	Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error)
}
```

```go
h, err := durable.Open(dir, myModel, durable.Config{Tools: tool.Coding()})
c, err := h.Open(ctx, durable.ID{}, "my-model", "")
c.Send(durable.Input{Text: "ping"})
for ev := range c.Events() {
	// durable.Text, durable.CallStarted, durable.RunAnswered, ...
}
```

[`durable/example_test.go`](durable/example_test.go) is the full example, and `go test` runs it. The `chatgpt` package has a ready `Model`, but the ChatGPT login is part of the CLI. A library user passes `chatgpt.New` an access token of their own, or writes their own `Model`.

## Limits

- One machine only. `flock` sees only processes on the same kernel.
- A power loss may lose the last commits before SQLite's next sync, so text already shown can be lost in that case ([ADR-0003](docs/adr/0003-conversations-in-sqlite.md)).
- A tool's author declares it replay-safe, and nothing checks the claim.

## Docs

[docs/adr](docs/adr) holds the design decisions and why they were made. [GLOSSARY.md](GLOSSARY.md) defines the terms the code uses. The missing ADR numbers belong to decisions that were removed or merged into other records.

## License

MIT
