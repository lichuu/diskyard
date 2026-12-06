// ApiError carries the server's sentence, which is written to be shown as is.
export class ApiError extends Error {
  status: number;
  code: string;
  // Extra facts the UI can act on, such as a folder that does not exist yet.
  detail: Record<string, string> | null;
  constructor(message: string, status: number, code: string, detail: Record<string, string> | null = null) {
    super(message);
    this.status = status;
    this.code = code;
    this.detail = detail;
  }
}

// The paths are relative so the UI works under any prefix a proxy gives it.
export async function api<T = null>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch('api/' + path, {
    method,
    credentials: 'same-origin',
    headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 204) return null as T;
  let data: any = null;
  try {
    data = await res.json();
  } catch {
    // an empty or non-JSON body
  }
  if (!res.ok) {
    throw new ApiError((data && data.error) || `The request failed (${res.status}).`, res.status, (data && data.code) || '', (data && data.detail) || null);
  }
  return data as T;
}

export function asApiError(err: unknown): ApiError {
  if (err instanceof ApiError) return err;
  return new ApiError(err instanceof Error ? err.message : String(err), 0, '');
}
