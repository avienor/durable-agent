# M3: Durable conversations

> The plan for a finished milestone, as it stood when the milestone ended. It is not kept up to date: the code, the tests and the [ADRs](../adr/) say how Iona works now.

## Goal

Store every conversation so that a crash loses nothing the user has seen. `iona ask` keeps the question and the answer in a conversation that the user can continue later. A run that a crash cut off finishes when the user resumes it. This milestone builds the durable layer on top of M2's model client, the way pi's `durable` sits on `pi-ai`. The durable layer is a core package and the CLI only drives it ([ADR-0001](../adr/0001-core-is-a-library.md)).

A run still has exactly one turn, because there are no tools yet.

## Done when

1. `iona ask "..."` starts a new conversation. It prints the conversation's ID to stderr before the answer and stores the question and the answer in `~/.iona/iona.db`.
2. `iona ask -c <id> "..."` adds a question to that conversation and sends the whole conversation as history. An unknown ID prints `no conversation <id>` and exits 1.
3. `iona show <id>` prints the conversation's messages in order. Each message shows its role. An assistant message also shows its model and its stop reason. A turn's failed attempts appear under that turn, each with the reason it failed.
4. The CLI prints a text delta only after the delta is committed. When `iona` is killed with SIGKILL during an answer, the stored attempt holds every character that was printed.
5. `iona resume <id>` finishes a run that a crash cut off. It records the cut-off attempt as failed, waits out what is left of the backoff, requests the turn again and prints the new answer. When the conversation has no run to resume, it prints `nothing to resume` and exits 0.
6. A turn that fails with a retryable error is requested again after a backoff, and every attempt is stored. A turn gets at most 5 attempts, and crashes count toward them. After the fifth failure the run ends with `error`, and the CLI prints the last failure as M2 does.
7. These failures are retryable: a broken stream, HTTP 5xx, and HTTP 429 when the code is not `subscription_sharing_usage_limit_exceeded`. Other 4xx responses, `response.incomplete`, and plan usage running out end the run at once.
8. Ctrl-C ends the run as `aborted`, as in M2. The cut-off answer stays in the conversation as an aborted message, and nothing retries it. Ctrl-C during a backoff also ends the run as `aborted`, and no new attempt starts. `iona resume` reports `nothing to resume` for either case.
9. While one process runs a conversation, `iona ask -c` and `iona resume` on that conversation print `conversation <id> is busy` and exit 1. When the first process dies, the conversation is free at once.
10. `iona ask -c` on a conversation that has a run to resume prints `conversation <id> has an unfinished run; run iona resume <id>` and exits 1. The durable layer reports the unfinished run, and the CLI adds the advice, because the core does not know the CLI's commands.
11. Tests cover these cases with a fake model and no network access or sign-in:
    - A test starts a process that runs the durable layer over a real database, kills it with SIGKILL during an answer, and checks that the stored attempt holds every printed character. Another process then resumes the run and checks that the turn finishes.
    - A fake model fails twice with retryable errors and then answers. The test checks the answer and the three stored attempts.
    - A second process finds the conversation busy while the first one holds it.
12. A benchmark measures one delta commit on a real database file. The result goes into the Status section.

## Shape

- **Commit before show.** A conversation changes only through commits. A commit is one SQLite transaction, so either all of it is stored or none of it is. The CLI receives a delta from the durable layer only after the commit that holds the delta returns. pi states the same rule: "nothing is shown before its commit is stored".
- **SQLite in `~/.iona/iona.db`.** The driver is `modernc.org/sqlite`, which is pure Go and needs no cgo. The database runs in WAL mode. JSONL files were rejected because a commit that writes several records, and a half-written last line after a crash, would need code of our own. Postgres was rejected because a local CLI would need a database server.
- **The database states its schema version.** An `iona` that finds a version it does not know refuses to open the database. Stored data outlives the code that wrote it, and this check stops old code from misreading new data.
- **Stored messages are Iona's own types** ([ADR-0002](../adr/0002-own-message-types.md)). Opaque data is stored as it came, and Responses API JSON is never written to the database.
- **A turn has attempts.** Each request for a turn is one attempt. An attempt stores the text received so far and how the attempt ended. The turn's last attempt becomes the turn's assistant message, and only that message goes back to the model as history. A failed attempt's text stays in the record but is never sent. A retry repeats the whole turn, and the Responses API would not continue a cut-off message anyway. It would write a new one.
- **A crash is a failed attempt.** An attempt that has no end, in a conversation that no process holds, was cut off by a crash. `iona resume` records the attempt as failed with the reason `interrupted`, and the attempt counts toward the limit of 5. pi treats a crash the same way.
- **Ctrl-C is not a crash.** The user stopped the run on purpose, so the run ends and the aborted message stays in the conversation. The next `iona ask -c` sends it as history. M2 checked live that the API accepts a cut-off answer sent back as plain text.
- **The backoff is stored.** The durable layer commits a failed attempt together with the time when the next attempt may start. The waits are 1, 2, 4 and 8 seconds. After a restart, `iona resume` waits only for the time that is left.
- **One process holds a conversation, through `flock`.** A process that runs a conversation holds an exclusive `flock` on `~/.iona/locks/<id>.lock`. The kernel releases the lock when the process dies, so a free lock together with an attempt that has no end means a crash. No clock or heartbeat is involved. A lease with a heartbeat was rejected because it needs a clock and a goroutine that renews the lease, and those solve a problem that a single machine does not have.
- **The durable layer calls `model.Turn`.** It commits each delta in the `onText` callback and passes the delta to its own caller after the commit. When a commit fails, the callback returns the error and the turn stops, as M2 planned.

## Out of scope

- Tools (M4), the agent loop (M5), and runs with more than one turn
- Listing, deleting, renaming, or forking conversations
- Resuming a cut-off run without `iona resume`
- Waiting for a busy conversation instead of exiting
- More than one machine using the same database
- Migrating the database from one schema version to another
- Storing thinking, images, or a system prompt
- Usage and cost reporting

## Decided while implementing

- **The package and its API.** `internal/durable`. `Open(dir, model)` returns a `Harness` with `Ask`, `Resume` and `Read`. `Ask` with the zero `ID` starts a conversation. `Output.Begin` reports each attempt, after the commit that starts it, and `Output.Text` each delta. Two designs were sketched. Codex's was chosen over one that worked out a run's end from its attempts, because that one could not tell a Ctrl-C during a backoff from a run waiting to retry.
- **The tables.** `conversations`, `runs`, `attempts`, `deltas` and `parts` ([ADR-0003](../adr/0003-conversations-in-sqlite.md)). Each delta is a new row. Partial unique indexes allow one unfinished run per conversation and one unfinished attempt per run.
- **Conversation IDs.** 32 lowercase hex digits from `crypto/rand`.
- **What counts as a broken stream.** `model.ErrBrokenStream` marks a stream that broke, ended early or could not be parsed, where the stream reader sees it. Before it, a broken stream and a signed-out user were both plain errors. A request that fails before any response, such as a refused connection, is not retried.
- **`response.failed`.** Not retried. The live API sent none during M3.
- **`synchronous=NORMAL`.** SQLite's default here was `FULL`. With WAL, `NORMAL` loses no commit when a process crashes, only when the machine does. On this machine's btrfs disk a delta commit took about 38 µs with `NORMAL` and 1.4 ms with `FULL`. A live answer arrived at about 47 deltas a second, so neither slows the stream.
- **Messages for the CLI.** The core reports `conversation <id> has an unfinished run`, and the CLI adds `run iona resume <id>`.
- **The SIGKILL test kills a process of the test binary, not `iona`.** Driving the real binary against a fake server would need a way to point it at another URL, and with it the user's token. The CLI and the HTTP client were checked live instead.

## Status

Done on 2026-10-29. Checked against the live API:

- `iona ask` and `iona ask -c` keep a conversation, and `iona show` prints it.
- A SIGKILL during a 300-line answer: the cut-off attempt held exactly the 36 bytes printed before the kill. `iona show` reported the run as unfinished, `iona ask -c` refused it, and `iona resume` waited 1 s and finished the answer in attempt 2.
- A SIGINT during an answer ended the run as `aborted`, and `iona resume` printed `nothing to resume`.

Retries after HTTP 5xx and 429, and a conversation busy in another process, are covered only by the durable package's tests. The live API returned no 5xx or 429. `iona ask` while signed out stores a conversation whose only run failed with `not signed in`.

## Source

pi, [`packages/durable` README](https://github.com/earendil-works/pi/tree/main/packages/durable).
