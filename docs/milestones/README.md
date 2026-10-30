# Milestones

Each milestone has a spec in this folder (`m<N>-<name>.md`) and is built on a branch of the same name. A spec is the plan while its milestone is built. Once the milestone is done, the spec stays as it was and later work does not update it, so the specs of done milestones describe the past. The code, the tests and the [ADRs](../adr/) describe Iona now. pi durable is the main reference: before a milestone's core decisions, read how pi durable does it ([README](https://github.com/earendil-works/pi/tree/main/packages/durable)).

## Done

| | What | Spec |
|---|---|---|
| M1 | Sign in with ChatGPT: `iona login`, `iona logout`, token refresh | none; see the commits up to `69c805a` |
| M2 | `iona ask` streams one answer, nothing stored | [m2-ask.md](m2-ask.md) |
| M3 | Durable conversations: commit before show, retries, `iona resume` | [m3-conversations.md](m3-conversations.md) |
| M4 | Tools and the agent loop: `read`, `bash`, `write`, `edit`; intent before a call, replay only when safe | [m4-tools.md](m4-tools.md) |

## Later

After M4, Iona becomes a product. Two candidates, neither chosen: an everyday assistant for the browser, the web and notes, and an assistant that controls an Omarchy Linux desktop. Until then the core stays product-neutral. pi durable features beyond tools and the loop, such as compaction, subagents, child tasks, hooks and MCP, come in only when the chosen product needs them.

One idea for then: managed background commands. Since M4, a `bash` call kills what it leaves running, so the model cannot start a dev server with `&`. A call could instead ask to run in the background: Iona would keep the process and its output, and wake the model when it ends. The open question is durability: after a crash, a new Iona process cannot wait for a process it did not start, and a stored PID may by then belong to another process.
