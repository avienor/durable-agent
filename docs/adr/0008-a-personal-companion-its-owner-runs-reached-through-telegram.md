# Iona is a personal companion its owner runs, and a Telegram bot reaches it first

Iona is a companion for one person's own life. It learns about its owner over time and keeps a map of them: who they are, the people around them, their habits and their goals. It helps its owner grow and reminds them of what matters in hard times. Iona is open source. Each person installs it on a machine they control, so their map stays with them.

A companion has to reach its owner away from the desk, so Iona must answer from a phone. A phone app is too much work while the core is still being built. A Telegram bot is the first frontend on the phone. Each installation creates its own bot through BotFather. The bot fetches updates by long polling, so it needs no public address and runs on a laptop as well as on a home server. It is a thin frontend over the same core as the CLI ([ADR-0001](0001-core-is-a-library.md)).

pi does the same. Its `pi-chat` extension connects Telegram and Discord channels to a pi session, and each user creates their own bot ([pi-chat](https://github.com/earendil-works/pi-chat)). Iona does not copy pi-chat's micro-VM per channel or its memory files. How Iona keeps the map is decided separately.

## Consequences

- Telegram's servers see every message between the owner and the bot, because Telegram does not encrypt bot chats end to end. This is accepted while the core is built. The bot is a thin frontend, so another one can replace it without changes to the core.
- The bot answers only its owner's Telegram account. Anyone can find a bot and write to it, and Iona answers from its owner's map.
- Where Iona runs stays open. While the core is built it runs on the author's laptop. A reminder that must arrive while that laptop sleeps needs a machine that is always on, and that question is decided together with reminders.
- What the map holds and how Iona learns it are still open.
- [ADR-0017](0017-one-iona-process-serves-the-app-and-the-phone-reaches-it-over-a-private-network.md) replaces the Telegram bot with the Android app.
