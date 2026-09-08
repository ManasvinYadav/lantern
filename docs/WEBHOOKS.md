# Webhook Integrations

Lantern notifies Discord, Telegram, Gotify and any generic JSON endpoint when a service
moves between `up`, `down` and `degraded`.

Set a provider's environment variable, or save its URL from **Settings → Alerts &
Webhooks**, which stores it in the database and takes precedence over the environment.
The Settings drawer also sends a test message and shows the delivery log.

> **These URLs are credentials.** A Discord webhook URL lets anyone holding it post to your
> channel, and a Telegram URL embeds your bot token outright. `GET /api/webhooks` returns
> them in full, so that route has required auth since v0.60.0; before that it was
> reachable anonymously when only `LANTERN_AUTH_TOKEN` was set. It's refused to
> [viewers](CONFIG.md#users--roles) and to per-service scoped tokens, and changes are
> recorded in the [audit log](CONFIG.md#audit-log) by channel *name*, never the URL. They
> also ride along in any `GET /api/backup` snapshot. Don't commit them, and rotate
> anything that has been exposed.

## Providers

### 1. Discord
Create a Webhook in your Discord Server Settings -> Integrations -> Webhooks.
```env
LANTERN_WEBHOOK_DISCORD=https://discord.com/api/webhooks/YOUR_ID/YOUR_TOKEN
```

### 2. Telegram
Create a bot via `@BotFather` and retrieve your chat ID.
```env
LANTERN_WEBHOOK_TELEGRAM=https://api.telegram.org/bot<YOUR_BOT_TOKEN>/sendMessage?chat_id=<YOUR_CHAT_ID>
```

### 3. Gotify
Create a new Application in Gotify and copy the App Token.
```env
LANTERN_WEBHOOK_GOTIFY=https://gotify.yourdomain.com/message?token=<YOUR_APP_TOKEN>
```

### 4. Generic Webhook
For a custom backend, or any automation platform that accepts an incoming webhook,
Lantern can send standard JSON `POST` requests.
```env
LANTERN_WEBHOOK_GENERIC=https://your-domain.com/webhook/lantern
```

**Generic Payload Format:**
```json
{
  "service": "api-gateway",
  "old": "up",
  "new": "down",
  "message": "Connection refused"
}
```

## When Lantern actually sends

Five things sit between a status change and a notification. In order:

1. **Maintenance mode.** A service in maintenance never notifies, whether the toggle was
   flipped by hand or the service is inside a scheduled maintenance window.

2. **Flap dampening.** A `down` alert needs **two consecutive** `down` checks, and fires
   once per outage rather than once per check. A single bad check produces nothing at all:
   no down alert, and no recovery alert right behind it. A recovery only fires if the
   outage it ends was announced.

3. **[Quiet hours](CONFIG.md#notification-quiet-hours).** Inside the configured window,
   alerts are either dropped (`mute`) or queued and sent as one combined message per
   channel when the window closes (`digest`).

4. **[Dependencies](CONFIG.md#service-dependencies).** If the service has a parent and
   that parent, or any ancestor, is already down, the `down` alert is dropped. Recoveries
   and other transitions aren't affected.

5. **[Per-service alert routing](CONFIG.md#per-service-alert-routing).** A service can
   send its alerts to a subset of the configured channels. A service with no route alerts
   on every channel, so existing installs behave as before. Digests follow the same
   routing, so each channel's digest holds only the events routed to it.

Every attempt, successful or not, is written to the delivery log with its HTTP status and
error text. Read it at **Settings → Alerts & Webhooks** or `GET /api/webhooks/deliveries`.

Since v0.72.0 each channel has its own queue and worker, so a dead Discord endpoint can't
hold up Telegram or Gotify. Transport errors, 5xx and 429 are retried twice with a
backoff. Any other 4xx means the webhook is gone rather than busy, so it isn't retried.
Either way, dispatch is off the ingestion path and a slow endpoint never delays a status
write.

## Digest messages

A digest is one message per channel summarising everything that happened while quiet hours
were open, in order. Discord digests are embeds, and Discord caps an embed at 25 fields, so
a longer digest gets a trailing "…N more event(s) not shown" field rather than being
rejected outright.

The queue drains transactionally. A digest that fails to send isn't silently lost, and one
that succeeds isn't sent twice. Turning quiet hours off, or switching from `digest` to
`mute`, still flushes whatever is queued.
