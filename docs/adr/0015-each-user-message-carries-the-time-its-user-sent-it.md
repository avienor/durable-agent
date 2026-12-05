# Each user message carries the time its user sent it

The model is told when the user sent each message, so it knows what day it is and how much time passed between two messages. A user can reopen a conversation days later, and the send times tell the model how long passed. Each input stores its time, and the harness gives it to the model client as `Message.Sent`. The ChatGPT client puts it before the message's text as a part of its own, as in `2026-11-26 Thu 14:03 +03:00`, in the machine's time zone. A message's time never changes once it is stored, so the history keeps the same start from one request to the next, and the provider's prompt cache still matches it.

The time is the one the frontend gives. A frontend gives the time the user wrote the message, because the message may reach durable-agent hours later, for example when durable-agent's machine was asleep. The time durable-agent stores a message would then be wrong. The CLI gives no time, and the harness then stores the time it stores the input.

A message sent while the machine slept is from yesterday, so its time does not tell the model what day it is now. The harness gives the client the time it builds the request as `Request.Now`. When the history ends with a user message, the ChatGPT client ends that message with it, as in `Now: 2026-11-26 Thu 14:03 +03:00`. Only the end of the history changes, so the prompt cache still matches everything before it. A request that ends with tool results carries no current time.

## Considered Options

- **The current time with the last message only.** It tells the model the date, but not when each earlier message was sent. durable-agent sends the current time as well as each message's time.
- **The date in the instructions.** The start of every request would change each day, and the model would still not know the time of day.

## Consequences

- durable-agent upgrades the database only while no conversation's lock is held. A durable-agent from before schema version 6 that is still running would store inputs without a time, which the database would keep as 1970.
- A time is written in the time zone the process read when it started. After the user moves the machine to another time zone, a restarted durable-agent writes every earlier time again in the new one, and the prompt cache misses once.
