---
status: superseded by ADR-0017
---

# The bot token and the owner's ID live in a config file

`iona telegram` reads the bot's token and the owner's Telegram user ID from `telegram-config.json` in Iona's directory, as `{"token": "...", "owner_id": 123}`. The owner writes it, and Iona never writes it. The delivery record Iona writes is a separate file, `telegram.json` ([ADR-0011](0011-the-telegram-frontend-records-which-answers-reached-telegram.md)).

The token does not come from an environment variable, because the bash tool's commands inherit Iona's environment. A model that runs `env` would put the token in the conversation, and from there in a Telegram message. A file keeps the token out of that accidental path. It does not keep it from a model that reads the file on purpose, because tools run as the owner and Iona's directory is theirs.

## Considered Options

- **Environment variables.** Common for services, but the bash tool hands them to every command the model runs.
- **Command-line flags.** Any user of the machine can read them with `ps`.
- **A setup wizard.** Friendlier for a first run, but the file takes two fields, and the owner sets it up once.
