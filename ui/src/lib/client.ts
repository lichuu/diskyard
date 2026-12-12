import createClient from 'openapi-fetch';
import type { paths } from './api.gen';

// 100% auto-generated typed API client from Huma OpenAPI 3.1 spec.
// Zero hand-maintained types.ts!
export const api = createClient<paths>({
  baseUrl: '',
  credentials: 'same-origin',
});

export function apiErr(err: unknown): string {
  if (!err) return 'Unknown error';
  if (typeof err === 'string') return err;
  if (typeof err === 'object') {
    const e = err as Record<string, unknown>;
    if (typeof e.detail === 'string') return e.detail;
    if (typeof e.title === 'string') return e.title;
    if (typeof e.message === 'string') return e.message;
  }
  return String(err);
}

export function fmtBytes(bytes: number): string {
  if (!bytes) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  let n = bytes;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return `${n.toFixed(n >= 10 || i === 0 ? 0 : 1)} ${units[i]}`;
}
