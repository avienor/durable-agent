# A crash is a failed attempt and is retried; Ctrl-C ends the run

Each request for a turn is an attempt, and every attempt is stored. A turn gets at most 5 attempts, with waits of 1, 2, 4 and 8 seconds between them. When an attempt fails with a retryable error, durable-agent commits it together with the time when the next attempt may start. After a restart, `durable-agent resume` waits only for the time that is left. A crash counts as an attempt that failed with the reason `interrupted`, so it uses up one of the 5 attempts like any other failure.

Ctrl-C is different, because the user stopped the run on purpose. The run ends as `aborted` and nothing retries it. The cut-off answer stays in the conversation as an aborted message, and the next `durable-agent ask -c` sends it as history. Ctrl-C during a backoff wait also ends the run as `aborted`, and no new attempt starts.

Only the last attempt becomes the turn's message and goes back to the model. A failed attempt's text stays in the record but is never sent. A retry requests the whole turn again, because the Responses API cannot continue a cut-off message. It writes a new one.

## Considered Options

- **Keep the backoff in memory.** Simpler, but a crash during a wait would lose it. The next `durable-agent resume` would either retry at once or wait the full time again.
- **Do not count crashes toward the limit.** A request that crashes durable-agent every time would then be retried forever.
- **Treat Ctrl-C as a crash.** `durable-agent resume` would then restart an answer the user chose to stop.
- **Work out a run's end from its attempts, with no end stored on the run.** Sketched and rejected. It could not tell a Ctrl-C during a backoff from a run that is waiting to retry, because both have a failed last attempt and no new one.
