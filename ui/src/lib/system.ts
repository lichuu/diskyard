// Plain words for the System page: what a key or app may do, whether an
// alert destination works, and what each kind of destination asks for.

const SCOPE_WORDS: Record<string, string> = {
  admin: 'change everything',
  read: 'read everything',
  monitor: 'see health',
  'shares:write': 'change shares',
  'users:write': 'change share users',
  'storage:write': 'change storage',
  'jobs:run': 'run jobs',
};

/** "Can read everything", "Can change shares and run jobs". Admin wins over the rest. */
export function scopeWords(scopes: readonly string[] | null | undefined): string {
  const list = (scopes ?? []).map((s) => s.trim()).filter(Boolean);
  if (list.length === 0) return 'Can do nothing';
  if (list.includes('admin')) return 'Can change everything';
  const words = [...new Set(list.map((s) => SCOPE_WORDS[s] ?? s))];
  const last = words.pop()!;
  return `Can ${words.length > 0 ? `${words.join(', ')} and ${last}` : last}`;
}

export type Tone = 'on' | 'hold' | 'broken' | '';

/** A pill for an alert destination from what the background check last recorded. */
export function destinationHealth(r: {
  enabled: boolean;
  lastOkAt?: string;
  lastErrorAt?: string;
  lastError?: string;
}): { label: string; tone: Tone } {
  if (!r.enabled) return { label: 'Off', tone: 'hold' };
  const ok = Date.parse(r.lastOkAt ?? '');
  const bad = Date.parse(r.lastErrorAt ?? '');
  if (Number.isFinite(bad) && (!Number.isFinite(ok) || bad >= ok)) return { label: 'Not working', tone: 'broken' };
  if (Number.isFinite(ok)) return { label: 'Working', tone: 'on' };
  return { label: 'Not used yet', tone: '' };
}

export interface DestinationKind {
  value: string;
  label: string;
  /** The address field's label and an example. */
  endpoint: string;
  placeholder: string;
  /** The secret field's label, or '' when the kind has none. */
  secret: string;
}

export const DESTINATION_KINDS: readonly DestinationKind[] = [
  { value: 'ntfy', label: 'ntfy', endpoint: 'Topic address', placeholder: 'https://ntfy.sh/my-diskyard', secret: 'Token (optional)' },
  { value: 'smtp', label: 'Email', endpoint: 'Mail server', placeholder: 'mail.example.com:587', secret: 'Mail password' },
  { value: 'discord', label: 'Discord', endpoint: 'Webhook address', placeholder: 'https://discord.com/api/webhooks/…', secret: 'Token (optional)' },
  { value: 'slack', label: 'Slack', endpoint: 'Webhook address', placeholder: 'https://hooks.slack.com/services/…', secret: 'Token (optional)' },
  { value: 'telegram', label: 'Telegram', endpoint: 'Bot address', placeholder: 'https://api.telegram.org/bot<token>/sendMessage', secret: '' },
  { value: 'pushover', label: 'Pushover', endpoint: 'User or group key', placeholder: 'uQiRzpo4DXghDmr9QzzfQu27cmVRsG', secret: 'App token' },
  { value: 'gotify', label: 'Gotify', endpoint: 'Server address', placeholder: 'https://gotify.example.com', secret: 'App token' },
  { value: 'apprise', label: 'Apprise', endpoint: 'Notify address', placeholder: 'https://apprise.example.com/notify/diskyard', secret: 'Token (optional)' },
  { value: 'heartbeat', label: 'Uptime monitor', endpoint: 'Ping address', placeholder: 'https://hc-ping.com/00000000-0000-0000-0000-000000000000', secret: 'Token (optional)' },
  { value: 'webhook', label: 'Webhook', endpoint: 'Address', placeholder: 'https://example.com/hook', secret: 'Token (optional)' },
];

export function destinationKind(kind: string): DestinationKind {
  return DESTINATION_KINDS.find((k) => k.value === kind) ?? { value: kind, label: kind, endpoint: 'Address', placeholder: '', secret: 'Token (optional)' };
}
