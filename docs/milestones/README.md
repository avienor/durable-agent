# Milestones

Each milestone has a spec in this folder (`m<N>-<name>.md`) and is built on a branch of the same name. A spec is the plan while its milestone is built. Once the milestone is done, the spec stays as it was and later work does not update it, so the specs of done milestones describe the past. The code, the tests and the [ADRs](../adr/) describe iona now. pi durable is the main reference: before a milestone's core decisions, read how pi durable does it ([README](https://github.com/earendil-works/pi/tree/main/packages/durable)).

## Done

| | What | Spec |
|---|---|---|
| M1 | Sign in with ChatGPT: `iona login`, `iona logout`, token refresh | none; see the commits up to `69c805a` |
| M2 | `iona ask` streams one answer, nothing stored | [m2-ask.md](m2-ask.md) |
| M3 | Durable conversations: commit before show, retries, `iona resume` | [m3-conversations.md](m3-conversations.md) |
| M4 | Tools and the agent loop: `read`, `bash`, `write`, `edit`; intent before a call, replay only when safe | [m4-tools.md](m4-tools.md) |

## In progress

| | What | Spec |
|---|---|---|
| M5 | Steer: `iona chat` stays open, and a line typed during a run joins it after the current tool round | [m5-steer.md](m5-steer.md) |

## Later

After M5, Iona becomes a product. Two candidates, neither chosen: an everyday assistant for the browser, the web and notes, and an assistant that controls an Omarchy Linux desktop. Until then the core stays product-neutral. pi durable features beyond tools and the loop, such as compaction, subagents, child tasks, hooks and MCP, come in only when the chosen product needs them.

One idea for then: managed background commands. Since M4, a `bash` call kills what it leaves running, so the model cannot start a dev server with `&`. A call could instead ask to run in the background: Iona would keep the process and its output, and wake the model when it ends. The open question is durability: after a crash, a new Iona process cannot wait for a process it did not start, and a stored PID may by then belong to another process.

How others do it, as read in their code on 2026-10-30. Codex keeps the process in its own memory: when a command outlives a short yield time, the call returns a session ID, the model polls it with `write_stdin`, and the process dies with Codex. oh-my-pi's `async` jobs also live in its own process, and post their result into the conversation when they end. Its detached daemons run under a separate broker process and outlive it: the next broker finds them by the stored PID and reads their log file, but can no longer learn their exit code. pi durable has no background commands, though its tasks, durable sleep and `onWake` are what a call that wakes the model would build on. None of them makes the process itself survive a crash.

Two questions to settle then: how the model hears from the process (it polls, or Iona wakes it), and which process owns it (Iona, so a crash kills it, or a separate supervisor). Both wait on the runtime. Today a run goes on only while a frontend has its conversation open. `iona chat` keeps it open while the user works, but leaving stops the run, so nothing would hold the process after that.
