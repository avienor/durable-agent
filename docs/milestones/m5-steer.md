# M5: Steer

## Goal

Let the user talk to a run while it goes on. A frontend opens the harness once and keeps it open ([ADR-0007](../adr/0007-the-core-stays-open-in-its-hosts-process.md)). The CLI gets `iona chat`, which stays open and hands each line the user types to the conversation. A line typed while the model works waits in the conversation's inbox and joins the run after the current tool round. This is pi durable's steer.

Example: the model runs `bash` with `npm test`. The user types "use pnpm, not npm". When the `bash` call's result is committed, the input joins the run, and the next turn's request has the tool result followed by the new user message.

## Done when

This list is a draft. It grows as each open decision below is settled.

1. `iona chat [-model slug] [-c id]` stays open until the user ends it. Each line is an input to the conversation.
2. A line typed while no run goes on starts a run. A line typed while a run goes on joins that run after its current tool round.
3. An input is committed before `iona chat` shows that it was taken. A crash after that commit does not lose it.
4. `iona chat` prints what the core reports as plain lines: attempts, the model's text, tool calls with their output and results, inputs that wait, and inputs that join a run. Tests check the same reports with a fake model and no network access or sign-in.
5. Crash, resume, retry and replay behave as in M3 and M4.

## Shape

- **The core stays open** ([ADR-0007](../adr/0007-the-core-stays-open-in-its-hosts-process.md)). Handing in an input returns before the answer, and the run goes on inside the harness.
- **One process runs a conversation**, as before ([ADR-0004](../adr/0004-one-process-per-conversation-through-flock.md)). A second `iona chat` on a conversation that another process runs fails as busy.
- **A steer joins only after a tool round.** A turn the model is still writing is never cut off for a new input. pi places steers at the same point (its `postTools` boundary).
- **The core reports what happens as events on a channel.** Today `Output` holds callbacks that `Ask` calls on the caller's goroutine, and once handing in an input returns at once, that goroutine is gone. Instead the run sends each report, such as a tool call that is about to run, as a value on a channel, after the commit that holds it. `iona chat` prints them in one loop, and a test collects them in a slice and compares the slice with the reports it expects. A frontend that stops reading makes the run wait, as a slow print does today. Callbacks called from the run's goroutine were left out: the frontend's printing would run at the same time as its reading of input, and each new report would add a field to `Output`. Watching the store, as pi's `watch` does, was left out too: it serves late joins and reconnects, which no frontend needs yet.
- **Each open conversation has its own channel.** A frontend opens a conversation and gets a handle. The handle takes the conversation's lock when it opens and releases it when it closes, so the lock is held exactly while a frontend has the conversation open. The handle's `Events` channel is unbuffered: the run waits until the frontend takes each event. A frontend that takes an event has received it, which does not mean it was printed. `Close` ends a run that goes on (decision 5 says how), releases the lock, and closes the channel once the run's goroutine has stopped. A frontend that fails calls `Close`, since it cannot send an error into the run.

	```go
	c, err := h.Open(ctx, id)
	defer c.Close()
	for ev := range c.Events() {
		print(ev)
	}
	```

	A single channel for the whole harness, each event naming its conversation, was left out. With two conversations open in one process, such as a chat and a subagent it started, a frontend slow to take the subagent's events would also hold up the chat's run. pi's `watch` is per conversation too.
- **An event is one of a closed set of types.** `Event` is an interface with an unexported method, as `step` is in `loop.go`, so only the durable package can add kinds. Each kind holds only the fields it needs, and every field can be compared, so a test compares slices with `reflect.DeepEqual`. A run's failure is a string for the same reason.

	```go
	type Event interface{ isEvent() }

	type (
		AttemptStarted struct{ Turn, Attempt int } // Attempt counts from 1 in each turn
		Text           struct{ Delta model.TextDelta }
		CallStarted    struct {
			Call      model.ToolCall
			Execution int // 1, then 2 and on when a crash cut the call off and it runs again
		}
		CallOutput  struct{ CallID, Text string } // shown in full; only a bounded part is stored
		CallEnded   struct{ Result model.ToolResultMessage }
		InputQueued struct {
			Input InputID
			Text  string
		}
		InputJoined struct{ Input InputID }
		RunAnswered struct{}
		RunFailed   struct{ Failure string }
		RunAborted  struct{}
	)
	```

	A run ends with one of three kinds instead of one kind with a reason, so an answered run cannot carry a failure. `InputID` is a value whose contents other packages cannot read. Its form waits for decision 4. Codex designed the second candidate, the single channel. The three end kinds, the opaque `InputID` and `Execution` come from it.
- **Plain lines, no TUI.** The core's reports are what a frontend shows and what tests check. A TUI waits for the product choice and comes as its own package that reads the same reports. pi durable shows its own behavior the same way: its examples are plain scripts with a fake model, and its TUI is a separate package.

## Open decisions

In the order they are settled. Each one moves into "Shape" or "Decided while implementing" once the author decides it.

1. **How a frontend hands in an input.** A method on the open conversation's handle, and what becomes of `Ask`. How the caller learns that its input was answered or not.
2. **How the CLI still recognizes a failure that needs advice**, such as reaching the plan's usage limit, once a failure reaches it as a string in `RunFailed`. Codex's candidate gave `RunFailed` a kind for this.
3. **What a line typed during a run is.** Only a steer, or also a follow-up that waits for the run's answer. What happens to a waiting steer when the run answers, fails or is aborted before another tool round.
4. **How inputs are stored.** Today a run has exactly one question (`runs.question`, `Run.Question`). A run with steers has several, which changes the schema, the history sent to the model and `iona show`.
5. **What closing `iona chat` during a run is.** Today Ctrl-C ends the run as `aborted`. pi sends a request that a close stopped again.
6. **What `iona chat -c` does with an unfinished run.** Resume it at once, or wait for `iona resume`.
7. **What the run and the frontend share across goroutines**, and who writes it.

## Out of scope

- A TUI
- Work while no frontend is open, such as a system service
- Inputs from a separate process
- Compaction, hooks, subagents and MCP
- Managed background commands

## Status

Planning.

## Source

- pi, [`packages/durable` README](https://github.com/earendil-works/pi/tree/main/packages/durable), "Busy Conversations", and [`docs/spec.md`](https://github.com/earendil-works/pi/blob/main/packages/durable/docs/spec.md), section 6, "Submissions and inbox".
- [ADR-0007](../adr/0007-the-core-stays-open-in-its-hosts-process.md)
