# A request that does not fit is summarized and asked once more

When the model refuses a turn because the request does not fit in its context window, the run does not fail. A summary follows the refused attempt, and the turn is asked again with the summary in place of the older turns. The ChatGPT client reports the refusal as `model.ErrContextOverflow`, from the error code `context_length_exceeded`, whether the server refuses the request or fails the stream.

The refused turn is what the retry asks, so the summary never covers it, and the retry is the next attempt of the same turn. Every answered turn before it goes into the summary, so the retry sends as little as it can. When there is no answered turn to summarize, the run fails at once, as a summary could not make the request smaller. A turn gets one summary. Refused again after it, even after a retry for a busy server, the turn fails the run, so a compaction that does not help cannot loop.

A summary request carries the turns it covers, so it can be too big as well. A compaction gives each summary request a budget taken from the window, with room left for the summary. When the turns to summarize take more than the budget, the summary covers the oldest turns that fit and is partial, and the same commit that stores it opens another compaction for the rest, which carries the partial summary forward. When the model refuses a summary request anyway, the compaction is asked again with half of what it sent, down to a floor.

Each part covers at least one turn. A turn bigger than the budget loses its end in the summary request. A carried summary that fills most of the budget loses its end too, down to half the budget, so the turn the part covers always reaches the model.

## Considered Options

- **Leave the oldest turns out of the summary request.** One request always fits, but turns that no earlier summary carries are lost.
- **Send the whole request, and drop the oldest turn when the model refuses it.** It spends a request on every refusal, and the number of turns dropped would have to be stored for a crash to ask the same again.
- **Fail the run.** The conversation could then not go on.

## Consequences

- Each part is a compaction with its own row, attempts and `Compacted` event. `Read` lists every part, and `show` names the first by its reason and the rest as more parts.
- The budget is pinned with the turns a summary covers. Send opens a run's first attempt without knowing the window, so the run gives such a compaction its budget before it asks for the summary, after a crash too.
- An abort leaves no summary to open. A full answer the user stopped after ends the run answered, without the summary its size would ask for.
- The window the model list gives can be lower than what the server takes. A 300018-token request to a model the list gives 272000 was answered. Planning from the listed window only makes the parts smaller than they need to be.
