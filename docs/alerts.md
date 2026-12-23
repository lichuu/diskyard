# Alerts and notifications

`diskyard-web` checks the server every minute. A problem must be seen on two checks in a row before it is raised, and be gone on two checks before it is resolved, so a brief blip does neither. Raised alerts are under **System → Alerts → Alerts now**, in the bell at the top of the console, and in `diskyard alert list` (`--all` adds resolved ones).

An alert is a **warning** or **critical**.

## What raises an alert

| Source | Alert |
| --- | --- |
| Disks | A failed SMART health check (critical). Early signs of failure: reallocated or pending sectors, media errors, wear. Temperature over the limit. New errors since the last check, when **New disk errors** is on. |
| Pools | Space used over the limit. Full within the set number of days at the current rate. No scrub finished within the set number of days. Btrfs metadata nearly full (see [Storage](storage.md#btrfs-metadata-and-unallocated-space)). A SnapRAID disk missing or data errors (critical); a sync needed or the array not checkable (warning). |
| Jobs | The latest run failed. A scheduled job that has never completed a run, or has not succeeded within its schedule plus a grace period of at least two hours. |
| Services | Samba or NFS not running, Diskyard's generated Samba or NFS files not in effect, a remote mount down. |
| Storage | The storage report could not be read. |

## Limits

**System → Alerts → Alert limits**:

| Limit | Warning | Critical |
| --- | --- | --- |
| Hard disk temperature | 55 °C | 60 °C |
| SSD temperature | 70 °C | 80 °C |
| Pool space | 90 % | 95 % |
| Pool full in | 14 days | |
| Last scrub | 35 days | |
| Reminder | 24 hours | |

With **NVMe drive's own limits** on, the default, an NVMe drive is held to the warning and critical temperature it states for itself, often 80 °C or more. The SSD limits apply to other SSDs, and to an NVMe drive that states none. An SSD limit that is off is off for both.

**Reminder** is how long a problem stays raised before it is sent again. **New disk errors** is on by default.

## Where alerts go

Add destinations under **System → Alerts → Where alerts go**. Each destination has a minimum level, warning or critical, and gets the alerts at or above it when they are raised and when they are resolved.

| Type | Address |
| --- | --- |
| ntfy | topic address, such as `https://ntfy.sh/my-diskyard`; optional token |
| Email | mail server `host:port`, from, to, user name and password |
| Discord, Slack | webhook address |
| Telegram | bot address `https://api.telegram.org/bot<token>/sendMessage` and chat ID |
| Pushover | user or group key and app token |
| Gotify | server address and app token |
| Apprise | notify address and optional tag |
| Webhook | any `http(s)` address; receives JSON with `source`, `message`, `event` (`raised`, `resolved`, …), `level`, `key` and `timestamp` |
| Heartbeat | a ping address, such as Healthchecks, Uptime Kuma or Gatus |

Tokens and passwords are stored encrypted and never shown again. Each destination is sent to on its own, with a time limit per attempt and retries with back-off, so one that hangs does not hold up the others. The destination's card shows the last success, the last error and how many messages wait.

**Send a test** on a destination's card sends it a test message; `diskyard alert test` sends one to every enabled destination.

### Heartbeat

A heartbeat destination is pinged every *N* minutes (1 to 1440, default 1) while the server is healthy. Its monitor alerts you when the pings stop, so you learn of a server that is down or cannot reach the internet. With a critical alert, or a warning when you choose so, Diskyard pings the failure address instead.

For [Gatus](https://github.com/TwiN/gatus), add an external endpoint there and enter its address, `https://status.example/api/v1/endpoints/<group>_<name>/external`, with its token. A failure address is not needed: Diskyard reports to the same address whether the server is healthy, and if not, why. The reason then appears in the Gatus alert. It is cut to 300 characters.

### Push on this device

Under **System → Alerts**, **Turn on** sends the alerts as push notifications to the browser or phone you use. It needs a browser with Web Push and the console served over HTTPS (or on localhost).

## Metrics

`/metrics` serves Prometheus metrics to an [API key](accounts.md#api-keys) with the `monitor` scope (or more).
