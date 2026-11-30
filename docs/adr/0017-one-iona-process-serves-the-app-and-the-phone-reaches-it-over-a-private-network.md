# One Iona process serves the app, and the phone reaches it over a private network

The Android app ([ADR-0016](0016-the-phone-app-is-an-android-app-in-kotlin-and-jetpack-compose.md)) has to reach the core. The Telegram bot never had to. It fetched updates from Telegram, so the phone never needed an address for Iona. The app connects to Iona instead. Iona runs as one process that stays open, holds the owner's conversation and listens for the app. The phone reaches that process over a private network the owner sets up, such as Tailscale. The owner does not expose Iona to the public internet.

The process that answers the app is the process that holds the conversation, because only one process can open a conversation ([ADR-0004](0004-one-process-per-conversation-through-flock.md)). It is the system service that [ADR-0007](0007-the-core-stays-open-in-its-hosts-process.md) put off until a frontend needed it. The app is that frontend. The service is one more host around the same core ([ADR-0001](0001-core-is-a-library.md)).

OpenClaw does the same. One gateway process on a host serves its channels, and its Android app connects to the gateway's WebSocket over the local network or a Tailscale network ([OpenClaw Android](https://docs.openclaw.ai/platforms/android)). Codex tells users to reach a remote machine through a VPN or a mesh network and not to expose its app server to the internet ([Codex remote connections](https://learn.chatgpt.com/docs/remote-connections)).

## Considered options

- **A relay.** Iona connects out to a server, and the phone connects to the same server. The phone then needs no VPN. The ChatGPT app reaches a Codex desktop host this way, through OpenAI's relay. Someone has to run that server on the public internet. Messages between the owner and Iona pass through it, so the relay needs its own end-to-end encryption. A relay does not answer while the laptop sleeps either.
- **The core on the phone.** The app would embed the Go core with gomobile, and Iona would answer with no computer on. The `bash`, `read` and file tools act on the owner's computer, and Android stops apps that run in the background.

## Consequences

- The Telegram bot is removed, and Iona does not develop it further. The author designs the app around the companion, and Telegram's chat cannot show that design. Until the app talks to the core, the CLI is the only frontend.
- Where Iona runs is a choice of setup. The same process runs on the author's laptop now and on a machine that is always on once reminders need one. While the laptop sleeps, the app gets no answer.
- The owner installs and runs the private network. Iona does not configure it.
- The protocol between the app and Iona is still open. So is how the app proves it belongs to the owner, and how an answer reaches the phone while the app is closed or offline.
