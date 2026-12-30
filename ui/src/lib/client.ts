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

export { fmtBytes } from './helpers';

// Fetch and JSON errors reject the promise before the usual API error check.
export function requestError(error: unknown) {
  return { data: undefined, error: { detail: apiErr(error) } };
}
