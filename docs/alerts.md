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

1. **Put the service's address in a file only root can read.** The address
   usually carries a token, so it never goes in the config itself. The file
   holds the address and nothing else.

   ```sh
   sudo touch /etc/diskyard/ntfy.url
   sudo chmod 600 /etc/diskyard/ntfy.url
   ```

2. **Add an `alerts` block** to `/etc/diskyard/config.json`, inside the
   outer `{ }`:

   ```json
   "alerts": {
     "webhooks": [
       { "name": "phone", "format": "ntfy", "url_file": "/etc/diskyard/ntfy.url" }
     ]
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

`webhooks` is a list, so alerts can go to several places. What each
`format` needs:

| `format` | Needs |
| --- | --- |
| `ntfy`, `discord`, `slack` | `url_file`: the topic or webhook address. |
| `gotify` | `url_file`: the server's address. `token_file`: the application token, unless the address already ends in `?token=...`. |
| `pushover` | `token_file`: the API token. `user_file`: the user or group key. |
| `telegram` | `token_file`: the bot token. `chat_id`: the chat's number (negative for a group) or `@channelname`. |
| `apprise` | `url_file`: the Apprise server's address. Optional `key` (a saved configuration) and `tag` (which of its addresses to notify). |
| `json` | `url_file`: any address that takes a JSON POST. |

`packaging/config.alerts.example.json` has one of each.

### Send them by email

```json
"alerts": {
  "email": { "host": "smtp.example.com", "from": "nas@example.com",
             "to": ["you@example.com"], "username": "nas@example.com",
             "password_file": "/etc/diskyard/smtp.pass" }
}
```

The password goes in a file only root can read, like the address above.
The connection uses STARTTLS on port 587 unless you say otherwise:
`"tls": "tls"` for a server that wants TLS from the start (usually port
465), and `"port"` for another port.

`email` and `webhooks` can both be in the same `alerts` block.

### How often a problem is repeated

`"remind_hours": 12` in the `alerts` block repeats a lasting problem every
12 hours instead of every 24. `0` turns the reminders off.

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

1. **Put the check's address in a file only root can read**, as for alerts.

2. **Add a `heartbeat` block** to the config:

   ```json
   "heartbeat": { "kind": "uptime-kuma",
                  "url_file": "/etc/diskyard/heartbeat.url" }
   ```

3. **Restart diskyard.**

| Setting | What it is |
| --- | --- |
| `kind` | `gatus` (an external endpoint), `uptime-kuma` (a Push monitor) or `healthchecks` (Healthchecks.io or your own). |
| `url_file` | The file with the address: Gatus's own address, the Healthchecks ping address or the Uptime Kuma push address. |
| `token_file` | Gatus: the file with the endpoint's token. |
| `endpoint` | Gatus: the external endpoint's key, such as `core_diskyard`. |
| `interval_minutes` | How often to report. 5 if left out. |
| `fail_on_degraded` | `true` reports warnings as failures too. Left out, only a failed state is a failure. |

The address must be `https`. Plain `http` is accepted only to a private IP
address written as the address itself, never to a host name.


[Back to the README](../README.md)
