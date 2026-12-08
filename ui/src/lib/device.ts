// A short name for this browser, so a list of devices that get notifications
// can be told apart: "Safari on iPhone", "Firefox on Linux".
export function deviceLabel(ua: string, touchPoints = 0): string {
  let browser = 'Browser';
  if (/Edg(e|A|iOS)?\//.test(ua)) browser = 'Edge';
  else if (/OPR\/|Opera/.test(ua)) browser = 'Opera';
  else if (/SamsungBrowser\//.test(ua)) browser = 'Samsung Internet';
  else if (/Firefox\/|FxiOS\//.test(ua)) browser = 'Firefox';
  else if (/Chrome\/|CriOS\//.test(ua)) browser = 'Chrome';
  else if (/Safari\//.test(ua)) browser = 'Safari';

  let on = '';
  if (/iPhone|iPod/.test(ua)) on = 'iPhone';
  else if (/iPad/.test(ua) || (/Macintosh/.test(ua) && touchPoints > 1)) on = 'iPad';
  else if (/Android/.test(ua)) on = 'Android';
  else if (/Macintosh|Mac OS X/.test(ua)) on = 'Mac';
  else if (/Windows/.test(ua)) on = 'Windows';
  else if (/CrOS/.test(ua)) on = 'ChromeOS';
  else if (/Linux|X11/.test(ua)) on = 'Linux';
  return on ? `${browser} on ${on}` : browser;
}

// The server's public key as the bytes the browser's subscribe call wants.
export function keyBytes(base64url: string): Uint8Array<ArrayBuffer> {
  const b64 = base64url.replace(/-/g, '+').replace(/_/g, '/');
  const raw = atob(b64 + '='.repeat((4 - (b64.length % 4)) % 4));
  const out = new Uint8Array(new ArrayBuffer(raw.length));
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}
