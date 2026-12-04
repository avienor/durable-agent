# durable-agent sends its instructions with every request, and a conversation does not keep them

The instructions tell the model who durable-agent is. The host passes them in `durable.Config.Instructions`, and the harness sends them as the `instructions` field of every request. A conversation does not store them, so a host that changes them changes every conversation from its next turn on. The CLI builds them into the `durable-agent` binary from a Markdown file.

Codex stores the base instructions with each thread, and pi durable stores them in each conversation's agent document. A stored copy needs an update step for each conversation before a fix to the text reaches it. durable-agent keeps one copy, in the host's `Config`, so a fix reaches every conversation, old ones too.

## Considered Options

- **A file the user writes in durable-agent's directory.** The user could change the instructions without a build, but durable-agent would need a rule for a missing file. The harness takes the text from its host either way, so this stays easy to add.
- **Store the instructions with each conversation.** A resumed conversation would get the same text it started with, but a fix would reach an old conversation only through an update step for each one.

## Consequences

- Changing the instructions changes the start of every request, so the provider's prompt cache misses once after each change.
- The instructions hold no changing values such as the date. A value that changed on each request would make every request miss the prompt cache. Each user message carries the time it was sent instead ([ADR-0015](0015-each-user-message-carries-the-time-its-user-sent-it.md)).
