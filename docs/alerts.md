# Alerts and monitoring

diskyard tells you when a disk, a pool or a backup needs attention. It can
send that to a chat or phone service, to your browser as a notification, and
to the monitoring you already run.

## Alerts

Add an `alerts` block and restart. A webhook address usually carries a token,
so it lives in a root-only file too.

    "alerts": {
      "webhooks": [
        { "name": "phone", "format": "ntfy", "url_file": "/etc/diskyard/ntfy.url" }
      ],
      "email": { "host": "smtp.example.com", "from": "nas@example.com",
                 "to": ["you@example.com"], "username": "nas@example.com",
                 "password_file": "/etc/diskyard/smtp.pass" },
      "remind_hours": 24
    }

`format` is `ntfy`, `discord`, `slack`, `gotify`, `pushover`, `telegram`,
`apprise` or `json`; `packaging/config.alerts.example.json` shows the fields
each one takes. diskyard tells you once when
a problem starts, again every `remind_hours` while it lasts, and once when it
clears. `diskyard alerts test` sends a test message to every destination.
Browsers with notifications turned on (see
[Notifications on your phone](install.md#notifications-on-your-phone)) get
the same alerts, with or without an `alerts` block.

## Monitoring

diskyard answers two questions for the monitoring you already run. Both need
a key; make one that can read nothing else:

    diskyard key add monitoring --role monitor

- `GET /api/health` says `ok`, `degraded` or `failed`, with the problems in
  words. Add `?strict=1` and it answers 503 unless everything is ok, which is
  all a plain HTTP check needs.
- `GET /metrics` is for Prometheus: health, backups, jobs, pools, disks,
  shares and connected clients, all named `diskyard_...`.

Prometheus:

    scrape_configs:
      - job_name: diskyard
        scheme: https
        authorization: { credentials: dy_your_monitor_key }
        static_configs: [{ targets: ["nas.example.com"] }]

Gatus, asking diskyard:

    endpoints:
      - name: diskyard
        url: https://nas.example.com/api/health?strict=1
        headers: { Authorization: Bearer dy_your_monitor_key }
        conditions: ["[STATUS] == 200"]

Uptime Kuma: an "HTTP(s)" monitor on the same address, with the header
`Authorization: Bearer dy_your_monitor_key`.

diskyard can also report in by itself, so that a diskyard that has stopped
shows up as a missed check. Add a `heartbeat` block and restart:

    "heartbeat": { "kind": "gatus", "url_file": "/etc/diskyard/heartbeat.url",
                   "token_file": "/etc/diskyard/heartbeat.token",
                   "endpoint": "core_diskyard", "interval_minutes": 5 }

`kind` is `gatus` (an external endpoint), `uptime-kuma` (a Push monitor) or
`healthchecks` (Healthchecks.io or your own). The address goes in a file only
root can read. It reports a failure when something is failed; set
`"fail_on_degraded": true` to count warnings too. Plain `http` is accepted
only to a private IP address written as the address itself; use `https` for a
host name.


[Back to the README](../README.md)
