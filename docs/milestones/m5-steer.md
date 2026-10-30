# M5: Steer

## Goal

Let the user talk to a run while it goes on. A frontend opens the harness once and keeps it open ([ADR-0007](../adr/0007-the-core-stays-open-in-its-hosts-process.md)). The CLI gets `iona chat`, which stays open and hands each line the user types to the conversation. A line typed while the model works waits in the conversation's inbox and joins the run after the current tool round. This is pi durable's steer.

Example: the model runs `bash` with `npm test`. The user types "use pnpm, not npm". When the `bash` call's result is committed, the input joins the run, and the next turn's request has the tool result followed by the new user message.

## Done when

This list is a draft. It grows as each open decision below is settled.

1. `iona chat [-model slug] [-c id]` stays open until the user ends it. Each line is an input to the conversation.
2. A line typed while no run goes on starts a run. A line typed while a run goes on joins that run after its current tool round, or starts the next run when the run answers first.
3. An input is committed before `iona chat` shows that it was taken. A crash after that commit does not lose it.
4. `iona chat` prints what the core reports as plain lines: attempts, the model's text, tool calls with their output and results, inputs that wait, inputs that join a run, and inputs that were not sent. Tests check the same reports with a fake model and no network access or sign-in.
5. Crash, resume, retry and replay behave as in M3 and M4.

## Shape

- **The core stays open** ([ADR-0007](../adr/0007-the-core-stays-open-in-its-hosts-process.md)). Handing in an input returns before the answer, and the run goes on inside the harness.
- **One process runs a conversation**, as before ([ADR-0004](../adr/0004-one-process-per-conversation-through-flock.md)). A second `iona chat` on a conversation that another process runs fails as busy.
- **Every line typed during a run is a steer.** It joins the run after the current tool round. A turn the model is still writing is never cut off for a new input. When the run answers before another tool round, the waiting input starts the next run as soon as the answer is committed, so an input is never left waiting behind an answer. pi places steers at the same two points (its `postTools` and `final` boundaries). pi also has follow-ups, inputs that always wait for the run's answer. They were left out: in `iona chat` the user would have to mark each line as one or the other, and nothing needs the difference yet. When a run ends without an answer, because it failed or the user aborted it, an input still waiting is not sent. It gets `InputDropped`, and `iona chat` says it was not sent, so nothing reaches the model later behind the user's back. pi keeps such inputs after a failure until the next input, and withdraws them after an abort.
- **The core reports what happens as events on a channel.** Today `Output` holds callbacks that `Ask` calls on the caller's goroutine, and once handing in an input returns at once, that goroutine is gone. Instead the run sends each report, such as a tool call that is about to run, as a value on a channel, after the commit that holds it. `iona chat` prints them in one loop, and a test collects them in a slice and compares the slice with the reports it expects. A frontend that stops reading makes the run wait, as a slow print does today. Callbacks called from the run's goroutine were left out: the frontend's printing would run at the same time as its reading of input, and each new report would add a field to `Output`. Watching the store, as pi's `watch` does, was left out too: it serves late joins and reconnects, which no frontend needs yet.
- **Each open conversation has its own channel.** A frontend opens a conversation and gets a handle. The handle takes the conversation's lock when it opens and releases it when it closes, so the lock is held exactly while a frontend has the conversation open. The handle's `Events` channel is unbuffered: the run waits until the frontend takes each event. A frontend that takes an event has received it, which does not mean it was printed. `Close` stops the run's work without ending the run, so the run stays unfinished, releases the lock, and closes the channel once the run's goroutine has stopped. A frontend that fails calls `Close`, since it cannot send an error into the run.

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
		InputJoined  struct{ Input InputID }
		InputDropped struct{ Input InputID } // the run ended without an answer before the input joined
		RunAnswered  struct{}
		RunFailed    struct {
			Failure string
			Kind    FailureKind // FailureOther or FailureUsageLimit
		}
		RunAborted struct{}
	)
	```

	A run ends with one of three kinds instead of one kind with a reason, so an answered run cannot carry a failure. `InputID` is a value whose contents other packages cannot read. It is the input's row in `inputs`. Codex designed the second candidate, the single channel. The three end kinds, the opaque `InputID` and `Execution` come from it.
- **`Send` returns once the input is committed.** `c.Send(ctx, text)` stores the input and returns its `InputID`. The frontend learns the rest from events: `InputQueued` if a run goes on, `InputJoined` when the input joins a run, then the run's end. pi's `submit` returns a submission with a `wait` instead. That was left out because it gives a second way to learn what the events already say, and needs its own tracking of each input.
- **`Ask` and `Output` go.** `iona ask` stays as a command that exits: it opens the conversation, calls `Send`, prints events until the run ends, and closes. The loop lives in `cmd/iona`, and the durable package's tests move to `Open` and `Send` in the same change, so the core keeps one way to hand in an input.
- **A failure says whether it needs advice.** `RunFailed` has a `Kind` next to its `Failure` string: `FailureOther`, or `FailureUsageLimit` when the plan's usage ran out. The durable package sets it where it has the error, with `errors.Is(err, model.ErrUsageLimit)`, and the CLI adds the link to the usage page as it does today. The kind keeps the event comparable, which an `error` field would not be. Codex's candidate proposed it.
- **Schema version 3 stores each input as a row of `inputs`.** The row holds the text, the run it belongs to, and its state: `waiting`, `joined` or `dropped`. A joined input also holds where it joined: before the run's first turn, or after the tool results of an attempt (`after_attempt`, a foreign key into `attempts`). The row's `id` is the `InputID` and gives the order inputs were sent in. `runs.question` goes: the upgrade copies each run's question into `inputs` as joined before the first turn, in the same transaction as the rest of the upgrade.

	```sql
	CREATE TABLE inputs (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		run_id        INTEGER NOT NULL REFERENCES runs(id),
		text          TEXT NOT NULL,
		state         TEXT NOT NULL CHECK (state IN ('waiting', 'joined', 'dropped')),
		after_attempt INTEGER CHECK (after_attempt >= 1), -- NULL: before the first turn
		CHECK (state = 'joined' OR after_attempt IS NULL),
		FOREIGN KEY (run_id, after_attempt) REFERENCES attempts(run_id, number)
	) STRICT;
	```

	A waiting input belongs to the run it waits on. Each change of state shares a commit with what causes it:

	| What happens | One commit | Events after it |
	|---|---|---|
	| `Send` while no run goes on | a new run with the input joined before its first turn, and its first attempt | `InputJoined` |
	| `Send` while a run goes on | the input, waiting | `InputQueued` |
	| The next turn starts after tool results | every waiting input joined after the attempt with the calls, and the next attempt | `InputJoined` for each, then `AttemptStarted` |
	| The run answers with inputs waiting | the run's end, a new run, and the waiting inputs moved to it, joined before its first turn | `RunAnswered`, then `InputJoined` for each |
	| The run fails or is aborted | the run's end, and every waiting input dropped | `InputDropped` for each, then `RunFailed` or `RunAborted` |

	History sends the inputs joined before the first turn, then each turn, its tool results, and the inputs joined after it. `Run.Question` goes too: `Read` gives each turn the inputs that joined before it, and each run the inputs that were dropped. `next` learns of waiting inputs from the stored state, as it learns everything else, and the commit that joins them reads them in the same transaction, so an input sent at the same moment either joins this turn or waits for the next one.

	Codex designed the second candidate. Both came out as one row per input tied to an attempt, so there was no choice to make. The `state` column, the foreign key into `attempts`, and tying a waiting input to its run come from Codex's.
- **Ctrl-C stops the run, and leaving leaves it unfinished.** Ctrl-C during a run ends the run as `aborted`, as today ([ADR-0005](../adr/0005-a-crash-is-retried-ctrl-c-is-not.md)), and `iona chat` stays open for the next line. The handle has `Abort` for this. Leaving `iona chat` with Ctrl-D while a run goes on does not stop the run on purpose: the run stays unfinished, as after a crash, and continues the next time the conversation is opened. A `bash` call that leaving cut off gets `interrupted`, as after a crash ([ADR-0006](../adr/0006-a-cut-off-tool-call-runs-again-only-when-replay-safe.md)). pi does the same: stopping is its own call, `abort`, and a close is not a crash, so a request it stopped is sent again. Whether an attempt cut off this way uses up one of the turn's 5 attempts, as a crash does, is decided while implementing. Leaving that also aborts was left out: a run closed by mistake would be lost, and there would be no way to stop a run without leaving.
- **Opening a conversation resumes its unfinished run at once.** `Open` recovers what a crash or a leave cut off, as `Resume` does today, and the run goes on while the frontend reads its events. A line typed meanwhile is a steer. `ErrUnfinishedRun` and the advice to run `iona resume` go. `iona resume` stays as a command that exits: it opens the conversation, prints events until the run ends, and closes. Waiting for `iona resume` instead was left out: leaving a run unfinished is meant for going on with it later, and the open `iona chat` is where that happens.
- **Plain lines, no TUI.** The core's reports are what a frontend shows and what tests check. A TUI waits for the product choice and comes as its own package that reads the same reports. pi durable shows its own behavior the same way: its examples are plain scripts with a fake model, and its TUI is a separate package.

## Open decisions

In the order they are settled. Each one moves into "Shape" or "Decided while implementing" once the author decides it.

1. **What the run and the frontend share across goroutines**, and who writes it. One constraint from Codex's review: `Send` must be able to commit while the run waits for the frontend to take an event, or a frontend that types and prints on two goroutines could block itself.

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
