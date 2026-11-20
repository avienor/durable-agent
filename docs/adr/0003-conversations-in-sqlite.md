# Conversations live in SQLite, and text is committed before it is shown

The durable layer stores conversations in one SQLite database, `~/.iona/iona.db`, through the pure-Go driver `modernc.org/sqlite`. Each text delta is committed as its own row before the caller sees it, so a crash loses nothing the user has seen. A crash of the machine, rather than of the process, can lose the last commits ([ADR-0013](0013-sqlite-runs-in-wal-mode-with-synchronous-normal.md)). A SQLite transaction is all or nothing, which is the guarantee a commit needs. A local CLI needs no database server.

The schema stores each piece of state once. A run holds how it ended, and each of its inputs is a row of its own. An attempt holds how it ended and when the next attempt may start. The answer text exists only as delta rows, and the opaque data OpenAI needs back exists only as part rows, written when the attempt ends. Messages are put together from these rows when they are read. Turns are not stored either. An attempt that stopped with tool calls ends a turn, and the next attempt starts the next one. The database states its schema version in `PRAGMA user_version`, and Iona refuses a version it does not know, because stored data outlives the code that wrote it.

## Considered Options

- **JSONL files, one per conversation.** No dependency, but a commit that writes several records and a half-written last line after a crash both need code of our own.
- **Postgres.** It needs a server that a local CLI should not need.
- **One attempt row whose text is rewritten on every delta.** It is simpler to read, but the bytes written grow with the square of the answer's length. Delta rows are appended once each.
- **The backoff schedule and attempt limit as SQL `CHECK` constraints.** They would catch a bad row, but they repeat numbers that live in Go, and changing a number would need a schema change. Go is the only place that holds them.
