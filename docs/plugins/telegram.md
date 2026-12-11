# The telegram plugin

An official plugin (`plugins/telegram`): it sends the server's alerts to a Telegram chat. clowdrd
decides what is an alert (warnings and errors, deploys, recoveries) and drops a repeat of the same
one for ten minutes; the plugin writes the message and sends it.

```sh
clowctl plugin install telegram --env TELEGRAM_TOKEN=<bot token> --env TELEGRAM_CHAT_ID=<chat id>
clowctl platform status     # alerts: sent by telegram
```

A message reads `🔥 shop/api: exited with code 1`, then the last lines of the container's log after
a blank line; `⚠️` marks a warning and `✅` a deploy or a recovery.

| Variable | |
|---|---|
| `TELEGRAM_TOKEN` | the bot's token, from @BotFather |
| `TELEGRAM_CHAT_ID` | the chat it writes to; the bot must be a member |
| `TELEGRAM_API` | another Bot API server (default `https://api.telegram.org`) |

It runs with `events:alerts` and `net:egress` in 16 MB. A message Telegram refuses is tried three
times, then dropped and logged (`clowctl plugin logs telegram`).

## From `notify.telegram`

Before 0.10.0, clowdrd sent the alerts itself, with `notify.telegram` of `platform.yml`. That
setting still works: at start, clowdrd installs the telegram plugin with its token and chat (or
installs it again when they changed), so an upgraded server keeps its alerts with nothing to do.
When the plugin cannot be installed (no way to `ghcr.io`), `clowctl platform status` says that no
alert is sent.
