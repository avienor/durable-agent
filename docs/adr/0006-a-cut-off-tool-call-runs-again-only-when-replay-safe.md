# A tool call cut off by a crash runs again only when it is replay-safe

durable-agent commits a tool call's intent before the tool runs: the arguments, and whether the tool declared itself replay-safe. When a crash cuts the call off, `durable-agent resume` cannot know how far the tool got. A `bash` command may have half run, and it may even still be running, because a killed durable-agent cannot kill the command's children. So the call runs again only when the tool was replay-safe when the call started and still is in the code that resumes it. Otherwise the model gets an error result that says the call was interrupted and may have had part of its effect, together with the output stored before the crash. A tool that declares nothing is not replay-safe. Of the built-in tools only `read` is: running it twice leaves the same state as running it once.

pi durable does the same, including the two declarations: newer code can forbid a replay that older code allowed, but it cannot allow one that older code forbade. A call that crashes durable-agent 5 times is not run again, as a turn gets at most 5 attempts ([ADR-0005](0005-a-crash-is-retried-ctrl-c-is-not.md)).

Ctrl-C during a call is not a crash. durable-agent commits an abort mark on the run before it stops any call. Then each call that has not finished gets an `aborted` result, and the run ends. Without the mark, a crash between the Ctrl-C and the run's end would leave the same rows as a crash in the tool, and `durable-agent resume` would carry on with a run the user stopped.

## Considered Options

- **Run every cut-off call again, as a cut-off attempt is.** Asking the model again has no effect outside durable-agent, and running a tool can have one. A `bash` call that appended a line to a file would append it twice.
- **Never run a cut-off call again.** Safe, but a `read` cut off by a crash would cost the model a turn, and plan usage, to ask for the same file again.
- **Trust only the declaration in the running code.** A tool that was not replay-safe when the call started and is declared replay-safe now would run again a call that may have had part of its effect. Two yeses are needed so that a declaration can only become stricter.

## Consequences

A tool's author decides whether it is replay-safe, and nothing checks the claim. A tool wrongly declared safe repeats its effect after a crash.
