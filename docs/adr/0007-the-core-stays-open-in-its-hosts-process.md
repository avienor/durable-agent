# The core stays open in its host's process, and a frontend hands it inputs

Up to M4, each `iona ask` opens the harness, runs one input to its end, and exits. From M5, a frontend opens the harness once and keeps it open while the user works. Handing an input to a conversation returns at once. The run goes on inside the harness, and the frontend learns what happens through events. The CLI gets a command that stays open, `iona chat`.

The first thing this allows is a steer. While the model runs `bash`, the user types "use pnpm, not npm" into the same `iona chat`. The input waits in the conversation's inbox and joins the run after the current tool round. It reaches the model from inside the process that runs the conversation, so no second process is involved.

Durability does not change. Nothing is shown before its commit is stored, a crash still ends the process, and `Resume` goes on from the store as it does today ([ADR-0005](0005-a-crash-is-retried-ctrl-c-is-not.md), [ADR-0006](0006-a-cut-off-tool-call-runs-again-only-when-replay-safe.md)). The process stays open so that the user can talk to a run while it goes on. The store is still what lets the run survive a crash.

pi durable works the same way at this level. `Harness.open` returns an object that stays open over its storage. `submit` admits an input and returns a submission that the caller can wait for. The harness runs the turns and tool calls itself, and `watch` gives a frontend the committed state as it changes. Its README says "One process owns a storage at a time", so a steer in pi also arrives inside the process that runs the run. Iona copies this shape. It does not yet copy how pi builds it. M5 decides whether Iona needs tasks, a scheduler or documents like pi's.

Work while no frontend is open is out of scope. Something must then run the harness on its own, for example a system service. That becomes needed when something must happen while the user is away, such as a reminder, or waking the model when a background command ends ([milestones](../milestones/README.md)). The core is a library ([ADR-0001](0001-core-is-a-library.md)), so such a service would be one more host around the same harness. In pi, the same `Harness` runs in a Node.js process and in a Cloudflare Durable Object.

[ADR-0004](0004-one-process-per-conversation-through-flock.md) still holds. One process runs a conversation. A second `iona chat` on a conversation that another process runs fails as busy.

## Considered Options

- **Keep commands that exit, and carry a steer between processes through the database.** A second `iona ask -c` would write the input to an inbox table, and the running process would read the table after each tool round. It works with today's CLI, and the process that runs the conversation still holds its lock alone, since writing to the inbox needs no lock. But it shapes the core around a frontend that ADR-0001 calls thin. No input comes from a separate process today. If one has to later, this option comes back.
- **A system service now.** One background process runs every conversation, and frontends connect to it. It covers work while no frontend is open. It also adds a protocol between processes, a service to install, and a lifecycle to manage, before any product needs them.

## Consequences

- Handing in an input returns before the answer. M5 decides whether `Ask` changes or a new call comes beside it, and the CLI and tests change with it.
- An input has a life of its own in the store. It is stored when it is handed in, before it joins a run, so a crash cannot lose it. M5 decides what happens to a waiting input when the run answers, fails or is aborted before the next tool round, and how the frontend learns that.
- A run can hold more than one user input. Today a run has exactly one question (the `question` column of `runs`, and `Run.Question`). The schema, the history sent to the model and `iona show` change with it, which makes M5 larger.
- A command that exits can still be built on the open harness. It hands in one input, waits for its answer, and exits. pi's quick start does this with `submit` and `wait`.
- The harness runs work while the frontend reads the user's input, so the two share state across goroutines. M5 designs what they share.
- Closing the frontend while a run goes on stops the run. Today Ctrl-C ends a run as `aborted` ([ADR-0005](0005-a-crash-is-retried-ctrl-c-is-not.md)). pi treats a close differently: "A close is not a crash: a request it stopped is sent again." M5 decides which of the two a close is in Iona.
- M5 decides when the open process takes and releases a conversation's lock.
