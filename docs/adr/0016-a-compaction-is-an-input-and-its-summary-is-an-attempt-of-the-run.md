# A compaction is an input, and its summary is an attempt of the run

The user asks for a compaction by sending an input with `Compact` set. It takes the path every input takes. It starts a run when nothing goes on, waits while a run goes on, joins at the next turn boundary, is stored once per input key, and is dropped when its run fails or is aborted. The attempt that opens at that boundary asks the model for a summary instead of a turn. The commit that opens the attempt also writes a `compactions` row that pins the first turn kept, so a retry after a crash (ADR-0005) sends the same request. Once the attempt stops, later requests send the summary as a user message, then the kept turns. The conversation still stores every turn, so `Read` and `show` return all of them.

A compaction keeps the newest turns that fit in about 20000 tokens, counted as a quarter of their characters, and cuts only where a turn starts, so a tool call stays next to its result. When the whole history fits, it keeps only the newest turn, and summarizes a history of one turn whole, so a compaction the user asks for always summarizes something. pi and Codex keep the same amount. The summary is written by the run's model with a prompt of our own rather than by the ChatGPT backend, so it works with any `Model`.

## Considered Options

- **`Conv.Compact()` with its own tables.** Run and Attempt keep their old meaning. The summary request then needs a second copy of the delta, retry and recovery code, and the steering and dedupe rules of inputs would have to be written again for compactions.
- **Do nothing when the whole history fits.** pi does this without asking the model. A user who types `/compact` would see nothing happen.
- **Skip a failed compaction and go on with the turn.** The run fails instead. A summary request that fails five times points at a model server the next turn would fail on too, and the user can send the input again.

## Consequences

- Every reader of attempts tells a summary attempt from a turn attempt: turn numbering, the history a request sends, `Read`, and the rule that ends a run.
- A run that only compacted ends with `RunAnswered` and has no turns. `Read` lists its summary in `Run.Compactions`.
- The start of the history changes at each compaction, so the next request misses the prompt cache once.
- `compactions.reason` already allows `threshold` and `overflow`, because SQLite cannot change a CHECK constraint in place.
