# Alerts and monitoring

Get told when a disk, pool or backup needs attention:

- **Browser or phone notifications.** Turn them on in the Alerts page. See
  [Notifications on your phone](install.md#notifications-on-your-phone).
- **Chat, push services or email.** See [Alerts](#alerts).
- **Your existing monitoring**, such as Prometheus, Gatus or Uptime Kuma.
  See [Monitoring](#monitoring).

Each gets the same alerts: when a problem starts, every 24 hours while it
lasts, and when it clears.

## Alerts

### Send them to ntfy, Discord, Slack and others

1. **Open Alerts** and choose **Add a destination** under Where alerts go.
2. **Pick the kind** and enter a name, such as `phone`.
3. **Paste the address or token** from the service (see the table below).
4. **Save.** The address is checked before it's saved. Alerts go there from
   the next check, within five minutes. No restart needed.
5. **Choose Send a test** on its row and check that it arrived. If it
   failed, the row shows the service's response.

Add as many as you like. Only admins see this section.

| Kind | Asks for |
| --- | --- |
| ntfy | The topic URL, such as `https://ntfy.sh/your-topic`. |
| Discord, Slack | The channel's webhook URL. |
| Gotify | The server URL, plus the application token unless the URL ends in `?token=...`. |
| Pushover | The API token and the user or group key. |
| Telegram | The bot token, and the chat ID (negative for a group) or `@channelname`. |
| Apprise | The Apprise server URL. Optionally a configuration key and a tag. |
| Webhook (JSON) | Any URL that accepts a JSON POST. |

Addresses must use `https`. Plain `http` is only allowed to an IP address
on the server or your local network, such as `http://192.0.2.10:8080/...`.

### Addresses and tokens stay on the server

What you paste is stored in a file only root can read and is never shown
again. The page shows **Set**. To change it, choose **Edit**, then
**Replace**. Editing other fields leaves it as is.

**Delete** removes the destination and its saved secrets.

### Send them by email

Choose **Email** as the kind and fill in:

| Field | What it is |
| --- | --- |
| Mail server | Such as `smtp.example.com`. |
| Security | STARTTLS (port 587) for most servers. TLS for servers that need it from the start, usually port 465. None only for a mail server on the server itself. |
| Port | Only if it isn't the default. |
| From, To | Email addresses. Separate several recipients with commas. |
| User name, Password | If the server requires sign-in. The password is only sent encrypted. |

There's one email destination, and it can go to several people.

### Repeat interval

**Repeat alerts every** under Where alerts go sets how many hours pass
before an ongoing problem is sent again. `0` turns repeats off.

### Set them in the config file instead

Alert settings can also live in `/etc/diskyard/config.json`. The page then
shows them read-only, and the config always wins. To manage them in the page
again, remove the `alerts` block and restart.

1. **Put the service's address in a file only root can read.** Addresses
   usually contain a token, so they don't go in the config itself.

   ```sh
   sudo touch /etc/diskyard/ntfy.url
   sudo chmod 600 /etc/diskyard/ntfy.url
   ```

2. **Add an `alerts` block** inside the config's outer `{ }`:

   ```json
   "alerts": {
     "webhooks": [
       { "name": "phone", "format": "ntfy", "url_file": "/etc/diskyard/ntfy.url" }
     ],
     "remind_hours": 24
   }
   ```

3. **Restart diskyard.**

   ```sh
   sudo systemctl restart diskyard
   ```

4. **Send a test** to every destination:

   ```sh
   sudo diskyard alerts test
   ```

| `format` | Needs |
| --- | --- |
| `ntfy`, `discord`, `slack`, `json` | `url_file`: the topic or webhook address. |
| `gotify` | `url_file`: the server address. `token_file`: the application token, unless the address ends in `?token=...`. |
| `pushover` | `token_file`: the API token. `user_file`: the user or group key. |
| `telegram` | `token_file`: the bot token. `chat_id`: the chat. |
| `apprise` | `url_file`: the server address. Optional `key` and `tag`. |

For email, add an `email` block next to `webhooks` with `host`, `from`,
`to` (a list), and `username` with `password_file` if the server requires
sign-in. `tls` and `port` work as above.
`packaging/config.alerts.example.json` has an example of each.

## Monitoring

### Let your monitoring ask diskyard

1. **Create a key that can only read health.** It's shown once.

   ```sh
   sudo diskyard key add monitoring --role monitor
   ```

2. **Point your monitoring at one of these addresses**, with the header
   `Authorization: Bearer dy_...`.

| Address | Returns |
| --- | --- |
| `/api/health` | `ok`, `degraded` or `failed`, with the problems described. |
| `/api/health?strict=1` | The same, with status 503 unless everything is ok. Enough for a plain HTTP check. |
| `/metrics` | Prometheus metrics for health, backups, jobs, pools, disks, shares and connected clients, all named `diskyard_...`. |

**Prometheus**

```yaml
scrape_configs:
  - job_name: diskyard
    scheme: https
    authorization: { credentials: dy_your_monitor_key }
    static_configs: [{ targets: ["nas.example.com"] }]
```

**Gatus**

```yaml
endpoints:
  - name: diskyard
    url: https://nas.example.com/api/health?strict=1
    headers: { Authorization: Bearer dy_your_monitor_key }
    conditions: ["[STATUS] == 200"]
```

**Uptime Kuma**

Add an "HTTP(s)" monitor on `https://nas.example.com/api/health?strict=1`
with the header `Authorization: Bearer dy_your_monitor_key`.

### Have diskyard report in by itself

A heartbeat checks in with Gatus, Uptime Kuma or Healthchecks every few
minutes. If diskyard stops or the server goes down, the monitor sees a
missed check.

1. **Open Alerts** and choose **Set up a heartbeat**.
2. **Pick the monitor** and paste its address: the Push URL of an Uptime
   Kuma Push monitor, the ping URL of a Healthchecks check, or the Gatus
   URL with the external endpoint's token and key.
3. **Save**, then choose **Report now** to check that it arrives.

| Setting | What it does |
| --- | --- |
| Every | Minutes between reports. Default 5. |
| Report warnings as down | When off, only a failed state is reported as down. Warnings are reported as up, with the problem as the message. |

The address follows the same rule as alerts: `https`, or plain `http` only
to an IP address on the server or your local network.

To set it in the config file instead, use a `heartbeat` block. As with
alerts, the config wins and the page shows it read-only:

```json
"heartbeat": { "kind": "uptime-kuma", "url_file": "/etc/diskyard/heartbeat.url",
               "interval_minutes": 5 }
```

`kind` is `gatus`, `uptime-kuma` or `healthchecks`. Gatus also takes
`token_file` and `endpoint`. Every kind takes `fail_on_degraded`.

[Back to the README](../README.md)
