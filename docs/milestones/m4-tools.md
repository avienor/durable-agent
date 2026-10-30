# M4: Tools and the agent loop

> The plan for a finished milestone, as it stood when the milestone ended. It is not kept up to date: the code, the tests and the [ADRs](../adr/) say how Iona works now.

## Goal

Let the model use tools. When a turn has tool calls, Iona runs them, stores their results, and requests the next turn with the results, until a turn answers without tool calls. A run therefore has one or more turns. Each tool call's intent is committed before the tool runs, so a call that a crash cut off is found on resume and ends in a known way. The tools are `read`, `bash`, `write` and `edit`, the four that pi durable ships.

The roadmap planned the loop as M5. It moved here because a run stopped between a turn and its tool calls needs the same handling whether one more turn follows or many, and a real run of several turns is the best test of that handling.

## Done when

1. Before anything else, a live check shows how the backend takes function tools: how they are declared (the docs say "Group function/custom tools in namespaces or supply them through `additional_tools` input items"), and whether a `function_call` item goes back in `input` without the reasoning item that came with it. The answers go into "Decided while implementing".
2. `iona ask` offers the model `read`, `bash`, `write` and `edit`. When a turn has tool calls, Iona runs them and requests the next turn with every message so far, including the results. The run ends with the first turn that has no tool calls, and that turn's text is the answer.
3. The CLI prints each tool call, with its name and arguments, after the commit that holds its intent. It prints a call's output after the commit that stores the output that arrived with it, and its result after the commit that holds the result. Stored output is bounded and printed output is not, so a call that prints more than the bounds shows more than is stored.
4. The tool calls of one turn run in parallel. Their results go to the model in the order of the calls, whatever order they finish in. `write` and `edit` calls on the same file run one after the other within the process.
5. Tools run in the conversation's working directory: the directory `iona ask` was started in when it created the conversation. `iona ask -c` and `iona resume` use that directory, wherever they are started.
6. The model sees at most 50 KiB and 2,000 lines of a tool's output. `read` keeps the head and `bash` keeps the tail, both in whole lines. When text is dropped, the result tells the model how many lines and bytes were dropped.
7. `bash` reports a nonzero exit as an error result that holds the exit code. A command that runs past its timeout is killed with its whole process group, and the model gets an error result. A tool that fails in any other way, such as `edit` not finding the text to replace, gives the model an error result with the reason.
8. `read` is declared replay-safe. `bash`, `write` and `edit` are not, and a tool that declares nothing is not.
9. `iona resume` continues a run that a crash cut off at any point:
   - An unfinished attempt is handled as in M3.
   - A tool call whose intent was committed but has no result runs again when its stored declaration and its current declaration both say replay-safe. Otherwise it gets the error result `interrupted`, holding the output committed before the crash.
   - A tool call whose turn was committed but whose intent was not has not run yet, so it runs normally.
   - When every call of the last turn has a result, the next turn is requested.
10. A tool call cut off by crashes 5 times in a row is not run again. It gets an error result saying so, and the run goes on with the next turn.
11. Ctrl-C during a tool call kills the call, commits an `aborted` error result that holds the output committed so far, and ends the run as `aborted`. Calls of the same turn that have not finished get `aborted` results too, so every tool call in the conversation has a result. Ctrl-C between turns also ends the run as `aborted`. `iona resume` then prints `nothing to resume`, as in M3.
12. The durable layer takes a turn limit. When a run reaches it, the run ends with an error that names the limit. Zero means no limit. The CLI passes zero, because the user watches the run and can stop it with Ctrl-C.
13. `iona show` prints each turn's tool calls with their results, under the turn's assistant message.
14. Tests cover these cases with a fake model and no network access or sign-in:
    - A run of several turns: the fake model calls tools, gets their results, and then answers.
    - Two parallel calls that finish in reverse order reach the next turn in call order.
    - A process killed with SIGKILL during a `bash` call. Another process resumes the run, and the model gets `interrupted` with the output printed before the kill.
    - A process killed during a `read` call. The resumed run reads the file again.
    - A call cut off 5 times, Ctrl-C during a call, and a run that reaches the turn limit.
15. A live run with a real model reads a file, runs a command, edits a file, and answers. The result goes into the Status section.

## Shape

- **Tool calls and results are Iona's own types** ([ADR-0002](../adr/0002-own-message-types.md)). A tool call is a part of the assistant message: its ID, the tool's name, the arguments as JSON, and opaque data for OpenAI. A tool result is a message of its own, with the call's ID, the tool's name, text content and whether it is an error. pi-ai has the same split between `ToolCall` and `ToolResultMessage`.
- **The core does not choose tools.** The durable layer runs the tools its caller passes in, and the CLI passes the four built-in ones, as pi's `CodingTools` are installed by the app. A tool has a name, a description, a JSON schema for its arguments, a replay declaration, and a function that runs it and writes output as it goes ([ADR-0001](../adr/0001-core-is-a-library.md)).
- **The commits around a tool call**, in order:
  1. The turn's last attempt ends. Its commit holds the assistant message with the tool calls.
  2. For each call, an intent commit stores the arguments and the tool's replay declaration. The call runs only after this commit returns.
  3. While the call runs, its output is committed at most every 100 ms. Output not yet committed is committed within 1 s. A crash loses at most about that much output. These are pi's defaults.
  4. A result commit stores the bounded output and whether it is an error.
  5. When every call of the turn has a result, the next turn starts.
- **Replay needs two yeses.** A call runs again on resume only when the declaration stored with its intent and the tool's declaration in the running code both say replay-safe. Newer code can forbid a replay that older code allowed, but it cannot allow one that older code forbade. A tool that no longer exists counts as not replay-safe. This is pi's rule.
- **Every tool call ends with a result.** History sent to the model never has a call without a result, whether the call finished, crashed, was aborted, or never started. pi writes a result for each of these cases too.
- **Crashes count per call, like attempts per turn.** A call that crashes the process every time stops after 5 crashes, as a turn stops after 5 attempts ([ADR-0005](../adr/0005-a-crash-is-retried-ctrl-c-is-not.md)).
- **One model for a run.** Every turn of a run uses the model the run started with, because tool calls and their opaque data go back only to the model that wrote them.
- **Schema version 2.** The schema adds tables and changes none of version 1's. An `iona` with version 2 adds them to a version 1 database in one transaction, so conversations from M3 stay readable. A database with a version it does not know is still refused.

## Out of scope

- Asking the user before a tool runs. The core stays product-neutral, and a frontend can add a check later.
- Tools other than the four, images in `read`, and saving `bash`'s full output to a file
- Declaring a tool as one that must run alone
- Hooks, MCP, subagents and compaction
- A turn limit flag in the CLI
- Storing thinking, unless the live check in done-when 1 shows tool calls need it
- A system prompt

## Decided while implementing

- **How the backend takes tools** (done-when 1, checked live on 2026-10-29 with `gpt-6.1-sol`). Five requests, each from a throwaway program that was then deleted:
  - A plain top-level `tools` list of `{"type": "function", "name", "description", "parameters", "strict": true}` is accepted. Namespaces and `additional_tools` are not needed. The response echoes `tool_choice: "auto"` and `parallel_tool_calls: true`.
  - A tool call arrives as a `function_call` output item with an `id` (`fc_…`), a `call_id`, the tool's `name`, and `arguments` as a JSON string.
  - The next request sends the `function_call` item back in `input`, followed by a `function_call_output` item with the same `call_id` and the output as a string. It is accepted with or without the item's `id`. Iona keeps the `id` in the part's opaque data and sends it back, as it does for text.
  - Asked to read two files at once, the model put two `function_call` items in one turn. Their outputs, sent back in call order, were accepted, and the answer used both.
  - No reasoning item arrived, even with `reasoning.effort: "high"` and `include: ["reasoning.encrypted_content"]`. Tool calls therefore go back without one, and storing thinking stays out of scope.
  - `function_call_output` has no error field. An error result reaches the model only through its text.
- **The Go shape.** Two designs were sketched. Codex's kept explicit `turns` tables, let every tool call commit its own rows, and stored a bounded output snapshot. Ours grew M3's tables by three and had one goroutine commit everything. The chosen design is ours, with four parts taken from Codex's:
  - **One writer.** Tool goroutines never touch the database. They send output and their end on a channel, and the goroutine that runs the run commits it and only then calls `Output`. `Output` is therefore still called on the caller's goroutine, as in M3.
  - **Turns are derived, not stored.** An attempt that stopped with tool calls ends a turn. A pure function reads a run's stored state and returns what happens next: send an attempt, wait to retry, run the calls that have no intent, or end the run. `Ask` and `Resume` both loop over it, so a crash anywhere leaves a state it already handles.
  - **Taken from Codex's: the abort mark is committed first.** Ctrl-C commits "abort requested" on the run before stopping anything. Without it, a crash after Ctrl-C but before the final commit would look like a crash in a tool call, and resume would request another turn of a run the user stopped. pi commits `abortRequested` first for the same reason.
  - **Taken from Codex's: the turn limit is stored with the run**, so a resumed run keeps the limit it started with.
  - **Taken from Codex's: a tool result is its own type**, `model.ToolResultMessage`, not a `Message` with a third role, because a result has no stop reason or model. `Request.Messages` holds either kind through the `model.HistoryMessage` interface.
  - **Taken from Codex's: stored output is bounded.** Each run of a call keeps one row of at most 50 KiB, rewritten as output arrives, so a command that prints gigabytes does not fill the database. The CLI still prints all of it, after the commit of the tick it arrived in, as a terminal would. Only the stored part survives a crash: it is what the model reads, and what `iona show` and a resume see. Codex's review of the branch found that the spec still said output is printed only once a commit holds it.
  - **Packages.** `internal/tool` holds the `Tool` type, the result format the model reads, and the four built-in tools. `durable.Open` takes the tools, the working directory for new conversations, and the turn limit in a `Config`.
- **The tables.** Schema version 2 adds `workdirs`, `run_control` (the turn limit, the abort mark, and the failure of a run that no attempt explains, such as the turn limit), `tool_calls` (every call of every attempt, with its result once it has one) and `tool_runs` (one row per time a call started: its intent, its declarations then, and its bounded output). A call's crashes are the `tool_runs` rows that ended as `crashed`, so no counter is kept.
- **Notes for the model.** A result's text is the output, followed by a `<harness>` block with `[warn]` and `[error]` lines, as in pi: what was truncated, the exit code, or why the call was interrupted or aborted. The API has no error flag, so this block is how the model learns a call failed.
- **The tools' arguments.** `read`: `path`, `offset`, `limit`. `bash`: `command`, `timeout` in seconds, 120 when null. `write`: `path`, `content`. `edit`: `path`, `old_text`, `new_text`, where `old_text` must occur exactly once. Optional arguments are nullable and required, because strict schemas need every property listed.
- **`read`, `write` and `edit` refuse anything but a regular file.** `write` can still create a file that does not exist. A FIFO or a device can block in `open` or `read`, where Go cannot cancel the call, and Ctrl-C would then hang while the conversation's lock is held. `bash` can still `cat` such a file, and a cancel kills `bash`. A live run caught iona blocked inside a `read` of a FIFO.
- **A call that finished during a Ctrl-C keeps its result.** Only a call stopped mid-run gets `aborted`. Telling the model that a finished `write` was aborted would be false.
- **`Output.Begin`'s attempt counts per turn**, so the CLI prints "retrying" only for a real retry. The CLI prints the conversation's ID once, the model's text on stdout, and tool calls, their output and their results on stderr.

## Status

Done on 2026-10-29. Checked against the live API with `gpt-6.1-sol`, in a scratch `IONA_HOME`:

- One question made the model read a file, run `wc -l`, edit the file and answer, in four turns. The file changed, and `iona show` printed each call with its result.
- A SIGKILL during `bash "echo started; sleep 30; echo finished"`, after `started` was shown: `iona resume`, started from another directory, did not run the command again. The model got `started` and the `interrupted` note, and answered that the command was cut off.
- A SIGINT during the same kind of call killed `sleep`, ended the run as `aborted`, and `iona resume` printed `nothing to resume`.
- A copy of a real M3 database upgraded to version 2, and its conversations still show.

Covered only by the durable package's tests: the two-yeses rule in each direction, a call cut off 5 times, a crash after the abort mark, parallel calls finishing out of order, and the turn limit. A test checks that the abort mark is committed before a call is stopped; it fails when the two are swapped.

## Source

- pi, [`packages/durable` README](https://github.com/earendil-works/pi/tree/main/packages/durable) and [`docs/spec.md`](https://github.com/earendil-works/pi/blob/main/packages/durable/docs/spec.md), sections 7.3 and 8.
- OpenAI, "Sign in with ChatGPT" for open-source apps: [preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations).
