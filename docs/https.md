# HTTPS and reverse proxy

By default the console listens on `127.0.0.1:8480` over plain HTTP. Choose one of two ways to open it to your network: serve HTTPS directly, or put a reverse proxy in front. Both are set in [`/etc/diskyard/diskyard.env`](configuration.md#diskyardenv); restart `diskyard-web` after a change.

## Serve HTTPS directly

For example with certbot's certificate on port 443:

```ini
DISKYARD_LISTEN=0.0.0.0:443
DISKYARD_TLS_CERT=/etc/letsencrypt/live/nas.example.com/fullchain.pem
DISKYARD_TLS_KEY=/etc/letsencrypt/live/nas.example.com/privkey.pem
```

```bash
sudo systemctl restart diskyard-web
```

- A key that only root can read is fine. Before the console starts, the unit runs `diskyard serve copy-tls` as root, which copies the certificate and key into `/run/diskyard-web`, readable by `_diskyard` only.
- Set both files or neither. A certificate and key that do not load as a pair stop the start, with the reason in `journalctl -u diskyard-web`.
- The console reads the certificate when it starts. Restart it after each renewal, for example with `certbot renew --deploy-hook "systemctl restart diskyard-web"`.
- Serving HTTPS, sign-in cookies are always HTTPS-only.
- The service may bind ports below 1024: it has the one capability `CAP_NET_BIND_SERVICE`.

## Listen addresses

`DISKYARD_LISTEN` takes `host:port`. The console never listens on every interface unless you name `0.0.0.0` or `[::]`:

| Value | Reachable from |
| --- | --- |
| `127.0.0.1:8480` | this machine only (the default) |
| `192.0.2.10:8480` | the network of that address of this machine |
| `0.0.0.0:8480` | every IPv4 interface |
| `[::]:8480` | every interface |

An address without a host, such as `:8480`, is refused.

## Reverse proxy

Leave the console on `127.0.0.1:8480` and point the proxy there, passing the `Host` header through. With Caddy:

```text
nas.example.com {
    reverse_proxy 127.0.0.1:8480
}
```

Then set in `diskyard.env`:

```ini
DISKYARD_TRUSTED_PROXIES=127.0.0.1,::1
```

With it, Diskyard takes the browser's address from `X-Forwarded-For`, so the audit log and the sign-in limits see each browser, not the proxy. It trusts that header only from the addresses and networks listed. Caddy and Traefik set it by default; nginx needs:

```nginx
proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
```

The console's live updates use server-sent events on `/api/v1/events`: a proxy must not buffer that response.

## Plain HTTP on a trusted network

Sign-in cookies are HTTPS-only by default, so a browser cannot sign in over plain HTTP from another machine. To allow it on a network you trust:

```ini
DISKYARD_LISTEN=0.0.0.0:8480
DISKYARD_SECURE_COOKIES=false
```

Passwords and session cookies then cross the network unencrypted.

## Settings that need a public address

Under **System → Settings**:

- **Server address for shares** is the name or address in the connect addresses of each share (`\\nas.example.com\media`, `smb://nas.example.com/media`). Left empty, the console uses the name the browser reached it by, which behind a proxy may not be the file server's.
- The **Redirect URL** of [single sign-on](sso.md) must be the address the browser uses, ending in `/api/v1/auth/oidc/callback`.
