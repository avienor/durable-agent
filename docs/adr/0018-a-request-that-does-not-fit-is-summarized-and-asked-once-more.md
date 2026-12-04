# A request that does not fit is summarized and asked once more

When the model refuses a turn because the request does not fit in its context window, the run does not fail. A summary follows the refused attempt, and the turn is asked again with the summary in place of the older turns. A turn refused again right after a summary fails the run, so a compaction that does not help cannot loop. Codex asks again once per model step for the same reason. The ChatGPT client reports the refusal as `model.ErrContextOverflow`, from the code `context_length_exceeded` that Codex reads, whether the server refuses the request or fails the stream.

A summary request carries the turns it covers, so it can be too big as well. Like oh-my-pi, a compaction plans its requests from the window. One request takes at most 80% of the window less 16384 tokens of conversation, by the estimate of a quarter token per character. When the turns to summarize take more, the summary covers the oldest turns that fit and is partial, and the same commit that stores it opens another compaction for the rest, which carries the partial summary forward. Nothing is dropped. When the model refuses a summary request anyway, the compaction is asked again with half of what it sent, until that falls below oh-my-pi's floor of `min(16384, max(1024, window/8))` tokens. A single turn bigger than the budget loses its end in the summary request.

## Considered Options

- **Leave the oldest turns out of the summary request.** One request always fits, but turns that no earlier summary carries are lost.
- **Send the whole request, and drop the oldest turn when the model refuses it.** Codex does this while compacting. It spends a request on every refusal, and the number of turns dropped would have to be stored for a crash to ask the same again.
- **Fail the run.** The conversation could then not go on.

## Consequences

- Each part is a compaction with its own row, attempts and `Compacted` event. `Read` lists every part.
- The budget is pinned with the turns a summary covers. Send opens a run's first attempt without knowing the window, so a compaction that Send opens gets its budget just before its first request goes.
- The window the model list gives can be lower than what the server takes. A 300018-token request to a model the list gives 272000 was answered. Planning from the listed window only makes the parts smaller than they need to be.
