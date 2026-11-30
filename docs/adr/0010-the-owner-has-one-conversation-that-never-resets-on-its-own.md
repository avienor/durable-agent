# The owner has one conversation with Iona, and it never resets on its own

Iona writes every message of the owner to one conversation. No timer and no date ends it. The owner can start a new one, but that is for rare cases. A companion that learns about its owner over time ([ADR-0008](0008-a-personal-companion-its-owner-runs-and-reaches-from-a-phone.md)) should not forget the talk because a day passed, and the owner should not have to leave a conversation to go on talking.

A conversation that never ends outgrows the model's context. Compaction has to solve that, and it is decided separately. Until it exists, a new conversation is the way out of a conversation that has grown too long.

pi-chat gives its owner a `new` command for the same purpose.

## Considered Options

- **Reset after a period without messages, or every day.** The owner loses the thread of a talk that paused, and the companion forgets what it heard yesterday.
- **One conversation for each topic.** Parallel topics would be possible, but parallel threads are hard to follow on a phone, and the owner would have to pick a thread for every message.

## Consequences

- The process that serves the owner stores the current conversation's ID, so a restart goes on with the same conversation.
- That process keeps the current conversation open while it runs, and holds its lock ([ADR-0004](0004-one-process-per-conversation-through-flock.md)). `iona chat -c` on that conversation fails as busy meanwhile.
- Input keys are unique within one conversation ([ADR-0009](0009-an-input-sent-again-with-the-same-key-is-stored-once.md)). A message sent again after the owner started a new conversation would be stored twice, so a frontend settles every message it sent before a new conversation starts.
