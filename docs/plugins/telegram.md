# The telegram plugin

An official plugin (`plugins/telegram`): it delivers the notifications of the server's
[notification bus](../plugin-dev.md#notifications) to a Telegram chat — the server's alerts
(warnings and errors, deploys, recoveries; clowdrd drops a repeat of the same one for ten minutes)
and what other plugins send, such as a report. It is an ordinary plugin with `notify:deliver`: an
email or WhatsApp plugin is written the same way.

```sh
clowctl plugin install telegram --env TELEGRAM_TOKEN=<bot token> --env TELEGRAM_CHAT_ID=<chat id>
clowctl platform status     # alerts and notifications: delivered by telegram
```

A message reads `🔥 shop/api: exited with code 1`, then the last lines of the container's log after
a blank line; `⚠️` marks a warning, `✅` a deploy or a recovery, and `📣` the news another plugin
sends (a report); its warnings and errors take the marks above. A plugin's title goes in front of
its text.

| Variable | |
|---|---|
| `TELEGRAM_TOKEN` | the bot's token, from @BotFather |
| `TELEGRAM_CHAT_ID` | the chat it writes to; the bot must be a member |
| `TELEGRAM_API` | another Bot API server (default `https://api.telegram.org`) |

It runs with `notify:deliver` and `net:egress`, limited to 16 MB with 8 MB reserved, and on demand:
stopped after 10 minutes without a notification and started by the next one. A message Telegram
refuses is tried three times, then dropped and logged (`clowctl plugin logs telegram`);
`clowctl platform status` says when one last failed, until one gets through.

## From `notify.telegram`

Before 0.10.0, clowdrd sent the alerts itself, with `notify.telegram` of `platform.yml`. That
setting still works, as a declaration of the plugin, the same as `install: {telegram: {env: …}}`:
at start clowdrd installs it with that token and chat (or again when they changed), so an upgraded
server keeps its alerts with nothing to do. When it cannot be installed,
`clowctl platform status` says so.
