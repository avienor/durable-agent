# durable-agent

durable-agent is a durable agent harness: it runs conversations with a model and records them so that work survives a crash. These are the words its code and docs use.

## Language

**Run**:
Everything from one user input to the model's final answer to it: one or more turns. A run that a compaction request starts while nothing else goes on has no turn, and ends when its summary is stored.
_Avoid_: turn (for the whole exchange), request

**Turn**:
One response from the model, together with the tool calls in that response.
_Avoid_: model call, step, iteration

**Conversation**:
The stored record of messages between the user and the model, which later runs continue.
_Avoid_: session, thread, chat

**Attempt**:
One request for a turn or for a summary. A request that fails and is retried has several attempts. Only the last one becomes the turn's message or the summary.
_Avoid_: try, retry (for the request itself)

**Commit**:
One all-or-nothing write to the store. Nothing is shown to the user before the commit that holds it is stored. A tool call's output is the one exception: it is shown after the commit of the output that arrived with it, but only its bounded part is stored.
_Avoid_: save, flush

**Message**:
One utterance in a conversation, from either the user or the assistant (the model).
_Avoid_: item, entry (for this meaning)

**Stop reason**:
How an assistant message ended: the model finished it, an error cut it off, or the user aborted it. A message that did not finish still holds whatever arrived before it stopped.
_Avoid_: status, finish reason

**Instructions**:
The text that tells the model who durable-agent is and how to answer. It goes with every request for a turn and is not part of a conversation. A summary request has instructions of its own.
_Avoid_: system prompt, base instructions

**Tool call**:
A request in an assistant message to run one tool with given arguments. Its intent is committed before the tool runs.
_Avoid_: function call, action

**Tool result**:
The message that answers one tool call: the tool's output and whether it is an error. Every tool call gets exactly one, even when the call crashed, was aborted or never ran.
_Avoid_: tool output (for the whole message), observation

**Replay-safe**:
Said of a tool that may run again with the same arguments after a crash cut it off, because a second run leaves the same state as one run. `read` is replay-safe; `bash`, `write` and `edit` are not.
_Avoid_: idempotent (for the declaration), retryable

**Plan usage**:
Model use paid for by the user's ChatGPT subscription rather than by an API key.
_Avoid_: quota, credits

**Input key**:
A name a frontend gives a user input, so that the conversation stores the input once however many times the frontend sends it.
_Avoid_: request ID, idempotency key, dedupe ID

**Compaction**:
Replacing the older turns of a conversation with a summary in the requests that follow. The conversation still stores every turn.
_Avoid_: truncation, pruning, context reset

**Summary**:
The text the model writes for a compaction. Later requests send it as a user message in place of the turns it covers.
_Avoid_: handoff, checkpoint, compaction (for the text)

**Context window**:
How many tokens a model reads in one request, counting the instructions, the history and its answer. A run compacts when a turn nears it.
_Avoid_: context length, token limit, max tokens

**Effort**:
How hard a reasoning model thinks before it answers, one of the levels the model lists. Each run stores the effort it asks at, and the next run on the same model keeps it unless the user picks another. A run with no effort, or on another model with none picked, leaves the choice to the server.
_Avoid_: reasoning level, thinking budget
