# Conversations live in SQLite, and text is committed before it is shown

The durable layer stores conversations in one SQLite database, `~/.durable-agent/conversations.db`, through the pure-Go driver `modernc.org/sqlite`. Each text delta is committed as its own row before the caller sees it, so a crash of the durable-agent process loses nothing the user has seen. A SQLite transaction is all or nothing, which is the guarantee a commit needs. A local CLI needs no database server.

An answer costs one commit per delta, so the cost of one commit decides how fast text can appear. The database runs in WAL mode with `synchronous=NORMAL`. WAL lets `durable-agent show` read a conversation while another process writes to it. With WAL, `synchronous=NORMAL` loses no commit when the process crashes, and [ADR-0005](0005-a-crash-is-retried-ctrl-c-is-not.md) retries such a crash. A power loss or a kernel crash may lose the last commits before WAL's next sync, including text the user already saw. That is the one case where "nothing is shown before it is stored" does not hold. `BenchmarkDeltaCommit` measured a delta's commit on disk at about 38µs with NORMAL and about 1.4ms with FULL, which was SQLite's default here. The numbers come from the commit that chose NORMAL (b8c9c78).

The schema stores each piece of state once. A run holds how it ended, and each of its inputs is a row of its own. An attempt holds how it ended and when the next attempt may start. The answer text exists only as delta rows, and the opaque data OpenAI needs back exists only as part rows, written when the attempt ends. Messages are put together from these rows when they are read. Turns are not stored either. An attempt that stopped with tool calls ends a turn, and the next attempt starts the next one. The database states its schema version in `PRAGMA user_version`, and durable-agent refuses a version it does not know, because stored data outlives the code that wrote it.

## Considered Options

- **JSONL files, one per conversation.** No dependency, but a commit that writes several records and a half-written last line after a crash both need code of our own.
- **Postgres.** It needs a server that a local CLI should not need.
- **One attempt row whose text is rewritten on every delta.** It is simpler to read, but the bytes written grow with the square of the answer's length. Delta rows are appended once each.
- **The backoff schedule and attempt limit as SQL `CHECK` constraints.** They would catch a bad row, but they repeat numbers that live in Go, and changing a number would need a schema change. Go is the only place that holds them.
- **`synchronous=FULL`.** Each commit is on disk before it returns, even across a power loss. An answer of 1000 deltas spends about 1.4 seconds of its time in commits, against about 40ms with NORMAL.
- **The rollback journal instead of WAL.** Readers can then be blocked while a writer commits, so `durable-agent show` could wait on a running answer's commits.
