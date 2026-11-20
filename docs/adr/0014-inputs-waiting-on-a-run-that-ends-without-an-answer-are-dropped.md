# Inputs waiting on a run that ends without an answer are dropped

An input sent while a run goes on waits on that run and joins it after the current tool round ([ADR-0007](0007-the-core-stays-open-in-its-hosts-process.md)). When the run ends with an answer first, its waiting inputs start the next run, joined before that run's first turn, so no input is left behind an answer. When the run fails, or the user aborts it, its waiting inputs are dropped in the commit that ends the run, and the frontend gets `InputDropped` for each one. Nothing reaches the model later behind the user's back. The user stopped the run or saw it fail, and a dropped input is sent only if the user sends it again. The Telegram frontend lists the dropped inputs in its message about the run's end, so the owner can send them again.

## Considered Options

- **Start the next run with the waiting inputs, as after an answer.** A Ctrl-C would stop one run, and a steer typed just before it would start another that the user did not ask for.

## Consequences

The abort mark can commit after the run's goroutine last read the run, so the commit that ends a run reads the mark again before it decides whether its waiting inputs start the next run or are dropped.
