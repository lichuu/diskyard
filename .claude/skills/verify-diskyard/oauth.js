// The MCP client's side of OAuth, for the verification skill: register a
// client and print the address a browser opens (start), then trade the code
// the browser was sent back with for tokens and use them (finish). Run
// through "verify oauth start" and "verify oauth finish <address>".
// "verify oauth exchange <address>" only trades the code for tokens, which
// leaves the app connected for the list of connected apps.
// "verify oauth start api" asks for the HTTP API instead of /mcp; that is the
// request whose approval page offers "Look and change" on an instance with
// changes over MCP off, as the one "verify launch" starts is.
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');

const base = process.env.DISKYARD_URL.replace(/\/$/, '');
const stateFile = path.join(process.env.DISKYARD_WORK, 'oauth-client.json');
const redirect = base + '/verify-callback';
const mcpResource = base + '/mcp';

async function json(res) {
  const text = await res.text();
  try { return JSON.parse(text); } catch { return { raw: text }; }
}

async function token(params) {
  const res = await fetch(base + '/oauth/token', {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams(params).toString(),
  });
  return { status: res.status, body: await json(res) };
}

async function mcp(access, method) {
  const res = await fetch(base + '/mcp', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + access },
    body: JSON.stringify({ jsonrpc: '2.0', id: 1, method }),
  });
  return { status: res.status, body: await json(res), challenge: res.headers.get('www-authenticate') };
}

(async () => {
  const [cmd, arg] = process.argv.slice(2);
  if (cmd === 'start') {
    const resource = arg === 'api' ? base + '/api' : mcpResource;
    const reg = await fetch(base + '/oauth/register', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ client_name: 'Verify client', redirect_uris: [redirect], token_endpoint_auth_method: 'none', application_type: 'native' }),
    });
    const client = await json(reg);
    if (reg.status !== 201) { console.error('register:', reg.status, client); process.exit(1); }
    const verifier = crypto.randomBytes(32).toString('base64url');
    const challenge = crypto.createHash('sha256').update(verifier).digest('base64url');
    const state = crypto.randomBytes(8).toString('hex');
    fs.writeFileSync(stateFile, JSON.stringify({ clientId: client.client_id, verifier, state, resource }), { mode: 0o600 });
    const q = new URLSearchParams({ client_id: client.client_id, redirect_uri: redirect, response_type: 'code', state,
      code_challenge: challenge, code_challenge_method: 'S256', resource });
    console.log('registered client ' + client.client_id);
    console.log('open=/oauth/authorize?' + q.toString());
    return;
  }
  if (cmd === 'finish') {
    const saved = JSON.parse(fs.readFileSync(stateFile, 'utf8'));
    const resource = mcpResource;
    const back = new URL(arg);
    if (back.searchParams.get('error')) { console.log('refused: ' + back.searchParams.get('error') + ' ' + (back.searchParams.get('error_description') || '')); process.exit(1); }
    const checks = [];
    const check = (ok, what) => { checks.push((ok ? 'ok   ' : 'FAIL ') + what); };
    check(back.searchParams.get('state') === saved.state, 'state came back unchanged');
    check(back.searchParams.get('iss') === base, 'iss names this server');
    const t = await token({ grant_type: 'authorization_code', code: back.searchParams.get('code'), redirect_uri: redirect,
      client_id: saved.clientId, code_verifier: saved.verifier, resource });
    check(t.status === 200 && t.body.access_token?.startsWith('dya_'), `code for tokens (${t.status}, scope ${t.body.scope})`);
    if (t.status !== 200) { console.log(checks.join('\n')); console.log(t.body); process.exit(1); }
    const list = await mcp(t.body.access_token, 'tools/list');
    check(list.status === 200 && Array.isArray(list.body.result?.tools), `tools/list with the token (${list.status}, ${list.body.result?.tools?.length} tools)`);
    const r = await token({ grant_type: 'refresh_token', refresh_token: t.body.refresh_token, client_id: saved.clientId, resource });
    check(r.status === 200 && r.body.refresh_token !== t.body.refresh_token, `refresh (${r.status})`);
    const reuse = await token({ grant_type: 'refresh_token', refresh_token: t.body.refresh_token, client_id: saved.clientId });
    check(reuse.status === 400 && reuse.body.error === 'invalid_grant', `reused refresh token refused (${reuse.status} ${reuse.body.error})`);
    const after = await mcp(r.body.access_token, 'ping');
    check(after.status === 401, `the reuse revoked the grant (${after.status})`);
    console.log(checks.join('\n'));
    process.exit(checks.some((c) => c.startsWith('FAIL')) ? 1 : 0);
  }
  if (cmd === 'exchange') {
    // Trade the code for tokens and stop there, so the app stays connected.
    const saved = JSON.parse(fs.readFileSync(stateFile, 'utf8'));
    const resource = saved.resource || mcpResource;
    const back = new URL(arg);
    const t = await token({ grant_type: 'authorization_code', code: back.searchParams.get('code'), redirect_uri: redirect,
      client_id: saved.clientId, code_verifier: saved.verifier, resource });
    console.log((t.status === 200 ? 'ok   ' : 'FAIL ') + `code for tokens (${t.status}, scope ${t.body.scope})`);
    process.exit(t.status === 200 ? 0 : 1);
  }
  console.error('usage: verify oauth start [api] | verify oauth exchange <address> | verify oauth finish <address the browser was sent to>');
  process.exit(2);
})();
