# The core stays open in its host's process, and a frontend hands it inputs

A frontend opens the harness once and keeps it open while the user works. Handing an input to a conversation returns at once. The run goes on inside the harness, and the frontend learns what happens through events. The CLI command that stays open is `durable-agent chat`.

This allows a steer. While the model runs `bash`, the user types "use pnpm, not npm" into the same `durable-agent chat`. The input waits in the conversation's inbox and joins the run after the current tool round. It reaches the model from inside the process that runs the conversation, so no second process is involved.

The store still makes a run durable. Nothing is shown before its commit is stored, a crash ends the process, and `Resume` goes on from the store ([ADR-0005](0005-a-crash-is-retried-ctrl-c-is-not.md), [ADR-0006](0006-a-cut-off-tool-call-runs-again-only-when-replay-safe.md)). One process runs a conversation ([ADR-0004](0004-one-process-per-conversation-through-flock.md)), so a second `durable-agent chat` on a conversation that another process runs fails as busy.

Work while no frontend is open is out of scope. It becomes needed when something must happen while the user is away, such as a reminder, or waking the model when a background command ends. The core is a library ([ADR-0001](0001-core-is-a-library.md)), so a system service that runs the harness would be one more host around it.

## Considered Options

- **Keep commands that exit, and carry a steer between processes through the database.** A second `durable-agent ask -c` would write the input to an inbox table, and the running process would read the table after each tool round. The process that runs the conversation still holds its lock alone, since writing to the inbox needs no lock. But it shapes the core around a frontend that ADR-0001 calls thin. No input comes from a separate process today. If one has to later, this option comes back.
- **A system service now.** One background process runs every conversation, and frontends connect to it. It covers work while no frontend is open. It also adds a protocol between processes, a service to install, and a lifecycle to manage, before any product needs them.

## Consequences

- A frontend opens a conversation with `Open` and hands in inputs with `Send`, which returns once the input is committed. Everything after that arrives as events on the conversation's own unbuffered channel, so `Send` returns nothing to wait on.
- An input is a row of `inputs` (schema version 3), stored before it joins a run. Every line typed during a run is a steer and joins after the current tool round. If the run answers first, waiting inputs start the next run. If it fails or is aborted, they are dropped (`InputDropped`), so nothing reaches the model later behind the user's back. Starting the next run with them instead would let a steer typed just before a Ctrl-C start a run the user did not ask for. An abort whose mark commits after the model finished its answer drops them too. The run then ends as answered, and its waiting inputs never join.
- `durable-agent ask` and `durable-agent resume` stay commands that exit: they open the conversation, print events until no run goes on, and close.
- The database is the only state the goroutines share. `Send` commits in its own transaction and wakes the run's goroutine, which sends every event, so their order holds.
- Ctrl-C ends the run as `aborted` ([ADR-0005](0005-a-crash-is-retried-ctrl-c-is-not.md)). Leaving `durable-agent chat` does not: the run stays unfinished, as after a crash, and goes on when the conversation is next opened.
