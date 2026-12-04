# One process runs a conversation, and a free flock means no process is running it

A process that runs a conversation holds an exclusive `flock` on `~/.durable-agent/locks/<id>.lock`. A second process that tries the same conversation fails at once with `conversation <id> is busy`. The kernel releases a `flock` when its process dies, however it dies, and `Conv.Close` releases it too. So when durable-agent takes the lock and finds an attempt with no end, no process is running that attempt. A crash cut it off, or its process closed the conversation and left the attempt open. durable-agent treats both as an interrupted attempt, and no clock or heartbeat is needed to know it.

This is how durable-agent tells an interrupted run from a run that is still going. `durable-agent resume` depends on it, and so does `durable-agent ask -c`, which finishes an unfinished run before it sends the question.

## Considered Options

- **A lease with a heartbeat.** The running process writes an expiry time to the database and renews it from a goroutine. Another process treats an expired lease as a crash. It works across machines, but it needs a clock, a renewal goroutine and a timeout to pick, and a slow process can lose its lease while it is still running. durable-agent runs on one machine, so it has none of the problems a lease solves.
- **No lock.** Two processes could append attempts to the same run, and an attempt with no end could belong to a crash or to a process still streaming.
- **Wait for a busy conversation instead of failing.** Left out. Failing at once is simpler, and the user can run the command again.

## Consequences

Lock files are never deleted, because another process may have one open. durable-agent cannot share one database between machines: `flock` only sees processes on the same kernel.
