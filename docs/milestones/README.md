# Milestones

Each milestone has a spec in this folder (`m<N>-<name>.md`) and is built on a branch of the same name. pi durable is the main reference: before a milestone's core decisions, read how pi durable does it ([README](https://github.com/earendil-works/pi/tree/main/packages/durable)).

## Done

| | What | Spec |
|---|---|---|
| M1 | Sign in with ChatGPT: `iona login`, `iona logout`, token refresh | none; see the commits up to `69c805a` |
| M2 | `iona ask` streams one answer, nothing stored | [m2-ask.md](m2-ask.md) |
| M3 | Durable conversations: commit before show, retries, `iona resume` | [m3-conversations.md](m3-conversations.md) |

## Next

**M4: tools.** The model can ask Iona to run a tool and gets its result back. Each tool call is stored, and its intent is committed before the tool runs. The core decision is what happens when the process dies during a call: pi durable reruns a call on reopen only when the tool is declared replay-safe, and otherwise gives the model an `interrupted` result. First tools: `read` and `bash`, then `write` and `edit`, the four pi durable ships.

**M5: the agent loop.** A run has more than one turn: the model calls tools, sees their results, and goes on until it answers.

## Later

After M5, Iona becomes a product. Two candidates, neither chosen: an everyday assistant for the browser, the web and notes, and an assistant that controls an Omarchy Linux desktop. Until then the core stays product-neutral. pi durable features beyond tools and the loop, such as compaction, subagents, child tasks, hooks and MCP, come in only when the chosen product needs them.
