# Iona sends its instructions with every request, and a conversation does not keep them

The instructions tell the model who Iona is. They are a Markdown file built into the `iona` binary, and the harness sends them as the `instructions` field of every request. A conversation does not store them, so a new binary changes the instructions of every conversation from its next turn on.

Codex stores the base instructions with each thread, and pi durable stores them in each conversation's agent document. Their conversations are many and short, so a stored text only lives as long as a task. The owner of Iona has one conversation that never resets ([ADR-0010](0010-the-owner-has-one-conversation-that-never-resets-on-its-own.md)). Stored instructions would stay in that conversation for good, and a fix to them would never reach it.

## Considered Options

- **A file the owner writes in Iona's directory.** The owner could change the instructions without a build, but Iona would need a rule for a missing file. The harness takes the text from its host either way, so this stays easy to add.
- **Store the instructions with each conversation.** A resumed conversation would get the same text it started with, but the owner's one conversation would keep its first instructions forever.

## Consequences

- Changing the instructions changes the start of every request, so the provider's prompt cache misses once after each change.
- The instructions hold no changing values such as the date. A value that changed on each request would make every request miss the prompt cache. Each user message carries the time it was sent instead ([ADR-0015](0015-each-user-message-carries-the-time-its-owner-sent-it.md)).
