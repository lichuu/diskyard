# Alerts and monitoring

diskyard tells you when a disk, a pool or a backup needs attention. There
are three ways to hear about it:

- **A notification in your browser or on your phone.** Nothing to set up on
  the server: turn it on in the Alerts page. See
  [Notifications on your phone](install.md#notifications-on-your-phone).
- **A message to a chat or phone service, or an email.** Set up below.
- **The monitoring you already run**, such as Prometheus, Gatus or Uptime
  Kuma. Also below.

Every way gets the same alerts: once when a problem starts, again every 24
hours while it lasts, and once when it clears.

## Alerts

### Send them to ntfy, Discord, Slack and others

1. **Open Alerts** and choose **Add a destination** under Where alerts go.

2. **Pick the kind** and give it a name, such as `phone`.

3. **Paste the address or token** the service gave you. What each kind asks
   for is in the table below.

4. **Save.** diskyard checks the address before it keeps it, and alerts go
   there from the next check, within five minutes. Nothing needs a restart.

5. **Choose Send a test** on its row, and check that the message arrived.
   If it did not, the row says what the service answered.

You can add as many as you like. Only an admin sees this part of the page.

| Kind | Asks for |
| --- | --- |
| ntfy | The topic URL, such as `https://ntfy.sh/your-topic`. |
| Discord, Slack | The channel's webhook URL. |
| Gotify | The server URL, and the application token unless the URL already ends in `?token=...`. |
| Pushover | The API token and the user or group key. |
| Telegram | The bot token, and the chat's number (negative for a group) or `@channelname`. |
| Apprise | The Apprise server's URL. Optional: a configuration key, and a tag to pick which of its addresses to notify. |
| Webhook (JSON) | Any URL that takes a JSON POST. |

The address must use `https`. Plain `http` is accepted only to an IP address
on this machine or your own network, written as the address itself, such as
`http://192.0.2.10:8080/...`.

### Addresses and tokens stay on the server

What you paste is kept in a file only root can read, and is never shown
again: the page says **Set**. To change it, choose **Edit** and then
**Replace**. Editing anything else keeps it as it was.

**Delete** removes the destination and what was pasted for it.

### Send them by email

Choose **Email** as the kind, then fill in:

| Field | What it is |
| --- | --- |
| Mail server | Such as `smtp.example.com`. |
| Security | STARTTLS on port 587 for most servers; TLS for one that wants it from the start, usually port 465. None only for a mail server on this machine. |
| Port | Only if it is not the usual one. |
| From, To | Plain addresses. Several recipients are separated by commas. |
| User name, Password | If the server wants a sign-in. The password is only ever sent encrypted. |

There is one email destination; it can go to several people.

### How often a problem is repeated

**Repeat a problem every** under Where alerts go sets how many hours pass
before a lasting problem is sent again. `0` turns the reminders off.

### Set them in the config file instead

The same settings can live in `/etc/diskyard/config.json`. Then the page
shows them but cannot change them, and the config wins: diskyard never mixes
the two. To move them to the page, remove the `alerts` block and restart.

1. **Put the service's address in a file only root can read.** The address
   usually carries a token, so it never goes in the config itself.

   ```sh
   sudo touch /etc/diskyard/ntfy.url
   sudo chmod 600 /etc/diskyard/ntfy.url
   ```

2. **Add an `alerts` block** to the config, inside the outer `{ }`:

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

4. **Send a test message** to every place you set up:

   ```sh
   sudo diskyard alerts test
   ```

| `format` | Needs |
| --- | --- |
| `ntfy`, `discord`, `slack`, `json` | `url_file`: the topic or webhook address. |
| `gotify` | `url_file`: the server's address. `token_file`: the application token, unless the address already ends in `?token=...`. |
| `pushover` | `token_file`: the API token. `user_file`: the user or group key. |
| `telegram` | `token_file`: the bot token. `chat_id`: the chat. |
| `apprise` | `url_file`: the server's address. Optional `key` and `tag`. |

Email is an `email` block beside `webhooks`, with `host`, `from`, `to` (a
list), and `username` with `password_file` when the server wants a sign-in;
`tls` and `port` as above. `packaging/config.alerts.example.json` has one of
each.

## Monitoring

### Let your monitoring ask diskyard

1. **Make a key that can read the health and nothing else.** It is printed
   once.

   ```sh
   sudo diskyard key add monitoring --role monitor
   ```

2. **Point your monitoring at one of two addresses**, sending the key as
   `Authorization: Bearer dy_...`.

| Address | What it answers |
| --- | --- |
| `/api/health` | `ok`, `degraded` or `failed`, with the problems in words. |
| `/api/health?strict=1` | The same, but with status 503 unless everything is ok. This is all a plain HTTP check needs. |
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

With a heartbeat, diskyard reports in every few minutes to Gatus, Uptime
Kuma or Healthchecks. A diskyard that has stopped, or a server that is off,
then shows up there as a missed check.

1. **Open Alerts** and choose **Set up a heartbeat**.

2. **Pick the monitor** and paste its address: the Push URL of an Uptime
   Kuma Push monitor, the ping URL of a Healthchecks check, or Gatus's own
   address with the external endpoint's token and key.

3. **Save**, then choose **Report now** to check that it arrives.

| Setting | What it is |
| --- | --- |
| Every | How many minutes between reports. 5 unless you change it. |
| Report warnings as down | Off, only a failed state counts as down; a warning is reported as up, with the problem as its message. |

The same rule as for alerts applies to the address: `https`, or plain
`http` only to an IP address on this machine or your own network.

In the config file instead, it is a `heartbeat` block; as for alerts, the
config wins and the page then only shows it:

```json
"heartbeat": { "kind": "uptime-kuma", "url_file": "/etc/diskyard/heartbeat.url",
               "interval_minutes": 5 }
```

`kind` is `gatus`, `uptime-kuma` or `healthchecks`; Gatus also takes
`token_file` and `endpoint`, and every kind `fail_on_degraded`.

[Back to the README](../README.md)
