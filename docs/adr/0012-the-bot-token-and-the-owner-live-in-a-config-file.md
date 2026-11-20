# The bot token and the owner's ID live in a config file

`iona telegram` reads the bot's token and the owner's Telegram user ID from `telegram-config.json` in Iona's directory, as `{"token": "...", "owner_id": 123}`. The owner writes it, and Iona never writes it. The delivery record Iona writes is a separate file, `telegram.json` ([ADR-0011](0011-the-telegram-frontend-records-which-answers-reached-telegram.md)).

An owner rarely knows their user ID. With `owner_id` 0 the frontend answers nobody and logs the ID of each sender, so the owner starts it once, writes to the bot, and copies their ID from the log. It sends nothing then, so answers still waiting from before stay for the owner rather than go to no chat. A negative `owner_id` is a group's chat ID, and `iona telegram` refuses it.

The token does not come from an environment variable, because the bash tool's commands inherit Iona's environment. A model that runs `env` would put the token in the conversation, and from there in a Telegram message. A file keeps the token out of that accidental path. It does not keep it from a model that reads the file on purpose, because tools run as the owner and Iona's directory is theirs.

pi-chat keeps its bot token in its own config under `~/.pi/agent/chat/`, set through a `/chat-config` wizard, and finds the owner's chat by watching for a message, as Iona finds the owner's ID. Its agent runs in a micro-VM that never sees the token. Iona has neither the wizard nor the sandbox.

## Considered Options

- **Environment variables.** Common for services, but the bash tool hands them to every command the model runs.
- **Command-line flags.** Any user of the machine can read them with `ps`.
- **A setup wizard.** Friendlier for a first run, but the file takes two fields, and the owner sets it up once.
