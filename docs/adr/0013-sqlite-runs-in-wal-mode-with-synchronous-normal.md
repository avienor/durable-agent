# SQLite runs in WAL mode with synchronous NORMAL

Iona commits every text delta before it shows it ([ADR-0003](0003-conversations-in-sqlite.md)), so an answer costs one commit per delta, and the cost of one commit decides how fast text can appear. The database runs in WAL mode with `synchronous=NORMAL`. WAL lets `iona show` read a conversation while another process writes to it. With WAL, `synchronous=NORMAL` loses no commit when a process crashes, only when the machine crashes or loses power. `BenchmarkDeltaCommit` measured a delta's commit on disk at about 38µs with NORMAL and about 1.4ms with FULL, which was SQLite's default here. The numbers come from the commit that chose NORMAL (b8c9c78).

## Considered Options

- **`synchronous=FULL`.** Each commit is on disk before it returns, even across a power loss. An answer of 1000 deltas spends about 1.4 seconds of its time in commits, against about 40ms with NORMAL.
- **The rollback journal instead of WAL.** Readers can then be blocked while a writer commits, so `iona show` could wait on a running answer's commits.

## Consequences

A power loss or a kernel crash may lose the last commits before WAL's next sync, including text the user already saw. That breaks "nothing is shown before it is stored" for this one case. A crash of the Iona process alone, which ADR-0005 retries, loses nothing.
