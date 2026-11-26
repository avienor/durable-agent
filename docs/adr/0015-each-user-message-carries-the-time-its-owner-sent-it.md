# Each user message carries the time its owner sent it

The model is told when the owner sent each message, so it knows what day it is and how much time passed between two messages. The owner's one conversation never resets ([ADR-0010](0010-the-owner-has-one-conversation-that-never-resets-on-its-own.md)), so a gap of three days means something to a companion. Each input stores its time, and the request puts it before the message's text as a part of its own, as in `2026-11-26 Thu 14:03 +03:00`, in the machine's time zone. A message's time never changes once it is stored, so the history keeps the same start from one request to the next, and the provider's prompt cache still matches it.

The time is the one the frontend gives. Telegram gives the time the owner sent the message. When Iona's machine sleeps, Telegram holds the owner's messages, and Iona reads them hours later, so the time Iona stores a message would be wrong. The CLI gives no time, and the harness then stores the time it stores the input.

A message sent while the machine slept is from yesterday, so its time does not tell the model what day it is now. When the history ends with a user message, that message also ends with the time the request is built, as in `Now: 2026-11-26 Thu 14:03 +03:00`. Only the end of the history changes, so the prompt cache still matches everything before it. A request in the middle of a run ends with tool results and carries no current time.

## Considered Options

- **The current time with the last message only.** oh-my-pi puts the date and the working directory in a reminder with the user's message. That tells the model the date, but not when each earlier message was sent. Iona sends this too, but in addition to each message's time.
- **The date in the instructions.** The start of every request would change each day, and the model would still not know the time of day.

## Consequences

- Inputs stored before schema version 6 get the start of their run's first attempt. That is exact for an input that started its run, and at most a run's length off for one that waited on a run.
- An Iona from before schema version 6 that is still running would store inputs without a time, which the database would keep as 1970. So Iona refuses to upgrade the database while any conversation's lock is held, and says to stop the running process, such as `iona telegram`, first. An older process that opened the database but no conversation can still take a lock after the upgrade. This is accepted, because every frontend opens its conversation when it starts.
- A time is written in the time zone the process read when it started. After the owner moves the machine to another time zone, a restarted Iona writes every earlier time again in the new one, and the prompt cache misses once.
