# A run compacts after an answer that nears the context window

A run compacts on its own when the tokens of a turn, input and output, pass a limit below the model's context window. The limit leaves free 15% of the window, or 16384 tokens when that is more, as oh-my-pi does. With a 500000-token window, a run compacts after a turn that took more than 425000. The window comes from `Config.ContextWindow`. The CLI passes the ChatGPT client's, which reads `context_window` from the model list and assumes 272000 for a model that names none.

The check runs after an answer and between tool rounds. An answer that passes the limit does not end its run. A summary follows it, and the run ends once the summary is stored. oh-my-pi checks at the same points. Its threshold runs after the agent's turn ends and inside a long tool loop. A summary's own tokens never start another compaction, since they say nothing of the history after it.

## Considered Options

- **Check before the next request instead.** The summary would be written only when the user asks something more, and a conversation left alone would never pay for it. A run starts in `Send`, which stores the input and opens the first attempt in one commit without a network call, so the window is not known there. Moving the first attempt out of `Send` adds a run with no attempt, which abort, recovery and `Read` would each have to handle.
- **A window the user sets in the config.** It needs no request, but the user has to know the number and change it with the model. The model list gives it for every model the account may use.

## Consequences

- `ask` returns after the summary of an answer that passed the limit, not right after the answer.
- A run whose summary failed after a good answer ends failed, and the answer stays in the history.
- An error from `Config.ContextWindow` turns compaction off for that run. A request that then does not fit is summarized and asked again, as ADR-0018 records.
