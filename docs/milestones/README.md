# Milestones

Each milestone has a spec in this folder (`m<N>-<name>.md`) and is built on a branch of the same name. pi durable is the main reference: before a milestone's core decisions, read how pi durable does it ([README](https://github.com/earendil-works/pi/tree/main/packages/durable)).

## Done

| | What | Spec |
|---|---|---|
| M1 | Sign in with ChatGPT: `iona login`, `iona logout`, token refresh | none; see the commits up to `69c805a` |
| M2 | `iona ask` streams one answer, nothing stored | [m2-ask.md](m2-ask.md) |
| M3 | Durable conversations: commit before show, retries, `iona resume` | [m3-conversations.md](m3-conversations.md) |

## Next

**M4: tools and the agent loop** ([m4-tools.md](m4-tools.md)). The model can ask Iona to run a tool, gets its result back, and goes on until it answers, so a run has more than one turn. Each tool call is stored, and its intent is committed before the tool runs. When the process dies during a call, the call runs again on resume only when the tool is declared replay-safe; otherwise the model gets an `interrupted` result, as in pi durable. Tools: `read`, `bash`, `write` and `edit`, the four pi durable ships. The loop was planned as M5 and moved here, because a run stopped between a turn and its tools needs the same handling whether one more turn follows or many.

## Later

After M4, Iona becomes a product. Two candidates, neither chosen: an everyday assistant for the browser, the web and notes, and an assistant that controls an Omarchy Linux desktop. Until then the core stays product-neutral. pi durable features beyond tools and the loop, such as compaction, subagents, child tasks, hooks and MCP, come in only when the chosen product needs them.
