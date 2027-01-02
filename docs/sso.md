# Single sign-on (OIDC)

Diskyard can let people sign in with an OpenID Connect provider such as Pocket ID, Authentik, Authelia or Keycloak. Set it up under **System → Settings → Single sign-on**. Only an admin can change it.

## At the provider

Create an OIDC client for the authorization code flow, with a client secret and:

- the redirect URL `https://nas.example.com/api/v1/auth/oidc/callback`, with the address your browser uses for the console;
- the scopes `openid`, `profile`, `email` and `groups`. Diskyard reads the `groups` claim and the `email` claim with `email_verified`.

## In Diskyard

| Field | Value |
| --- | --- |
| Provider name | The name on the sign-in button: **Sign in with** *name*. |
| Issuer URL | The provider's issuer, such as `https://id.example.com`. |
| Client ID, Client secret | From the provider. The secret is stored encrypted and never shown again. |
| Redirect URL | The same URL as at the provider. |
| Disable password sign-in | Leaves single sign-on as the only way in. |

The issuer and redirect URLs must use `https`. Plain `http` is accepted only to `localhost` or a loopback address.

## Who may sign in

Access is denied by default. A provider account signs in only when it matches a rule, checked in this order:

1. **Admin** rules: the account becomes an admin.
2. **Viewer** rules: a viewer sees everything and changes nothing.
3. **Member** rules: a member can only set the SMB password of the share user linked to their email.

Each role has three lists, one entry per line: **Groups** (from the `groups` claim), **Verified emails** (counted only when the provider says the email is verified) and **Subjects (sub)**. The role is decided at each sign-in.

Diskyard refuses settings that would lock everyone out:

- at least one rule must exist;
- with **Disable password sign-in**, an admin rule must exist;
- without an admin rule, a local admin account must exist.

Saving the settings signs out everyone who signed in with single sign-on.

## Members and share passwords

A member signs in to a page with one form: the SMB password of the share user linked to their email. An admin links a share user to an email under **Shares → Share users**, or with:

```bash
sudo -u _diskyard diskyard user link alice alice@example.com
```

## People who signed in

Everyone who signed in with single sign-on is listed under **System → Accounts** with the role of their last sign-in. An admin can block such a person there.

## When the provider is down

With password sign-in on, local accounts still work. With **Disable password sign-in** on, nobody can sign in until the provider answers again. The same goes for a server rebuilt from a backup while the provider is still missing.

To turn password sign-in back on, set a password for `admin` on the server and change the setting with a temporary API key. Put the address from `DISKYARD_LISTEN` in `URL`:

```bash
URL=http://127.0.0.1:8480
systemd-ask-password 'New password' | sudo -u _diskyard diskyard passwd
KEY=$(sudo -u _diskyard diskyard key add way-in --scopes admin --json | jq -r .token)
curl -s -H "Authorization: Bearer $KEY" $URL/api/v1/config |
  jq '{config: (.oidc.disablePassword = false)}' |
  curl -sS --fail-with-body -X PUT -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d @- $URL/api/v1/config
sudo -u _diskyard diskyard key rm way-in
```

Single sign-on stays set up. If the console has no HTTPS address at that moment, see [Plain HTTP on a trusted network](https.md#plain-http-on-a-trusted-network).
