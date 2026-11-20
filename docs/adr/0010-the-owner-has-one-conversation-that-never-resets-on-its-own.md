# The owner has one conversation with Iona, and it never resets on its own

The Telegram frontend writes every message of the owner to one conversation. No timer and no date ends it. The owner can start a new one with `/new`, but that is for rare cases. A companion that learns about its owner over time ([ADR-0008](0008-a-personal-companion-its-owner-runs-reached-through-telegram.md)) should not forget the talk because a day passed, and the owner should not have to leave a conversation to go on talking.

A conversation that never ends outgrows the model's context. Compaction has to solve that, and it is decided separately. Until it exists, `/new` is the way out of a conversation that has grown too long.

Hermes Agent came to the same place. Its gateway once reset a chat's session after a period without messages, every day, or both. Its documentation now says "Gateway conversations do not reset after inactivity or at a daily boundary", the core ignores the old `session_reset` settings, and a time-based reset needs a separate plugin. Hermes compresses the context instead, and keeps `/new` and `/reset` for the owner to use. pi-chat also has a `new` command.

## Considered Options

- **Reset after a period without messages, or every day.** The old Hermes behavior. The owner loses the thread of a talk that paused, and the companion forgets what it heard yesterday.
- **One conversation for each Telegram reply thread.** Parallel topics would be possible, but a reply thread is hard to follow on a phone, and the owner would have to pick a thread for every message.

## Consequences

- The frontend stores the current conversation's ID, so a restart goes on with the same conversation.
- The frontend keeps the current conversation open while it runs, and holds its lock ([ADR-0004](0004-one-process-per-conversation-through-flock.md)). `iona chat -c` on that conversation fails as busy meanwhile.
- Input keys are unique within one conversation ([ADR-0009](0009-an-input-sent-again-with-the-same-key-is-stored-once.md)). The frontend confirms each Telegram update before it handles the next one, so a message Telegram sends again after a crash cannot land in the conversation a later `/new` started.
