// Typed fetch helpers for v2 recovery, snapshot browsing, share history,
// config backup/restore, user-email linking, and member self-service endpoints.
// Uses standard fetch with credentials: 'same-origin' matching ui/src/lib/client.ts.

export interface ApiResult<T> {
  data?: T;
  error?: string;
  status: number;
}

export interface ShareRecoveryStatus {
  name: string;
  path: string;
  lastSnapshotAt?: string;
  snapshotCount: number;
  lastBackupAt?: string;
  lastBackupStatus?: string;
  lastVerifiedAt?: string;
  lastVerifiedSummary?: string;
  status: string;
  backedUp?: boolean;
}

export interface RecoveryReadiness {
  overallStatus: string;
  poolHealthSummary: string;
  hasConfigBackup?: boolean;
  shares: ShareRecoveryStatus[];
}

export interface SnapshotFile {
  name: string;
  path: string;
  isDir: boolean;
  sizeBytes: number;
  modTime: string;
}

export interface SnapshotFilesResponse {
  files: SnapshotFile[];
}

export interface RestoreSnapshotFileRequest {
  path: string;
  targetDir?: string;
}

export interface RestoreSnapshotFileResponse {
  restoredPath: string;
  summary: string;
}

export interface PermissionWarning {
  share: string;
  path: string;
  severity: string;
  message: string;
}

export interface PermWarningsResponse {
  warnings: PermissionWarning[];
}

export interface ShareHistoryEntry {
  id: number;
  shareName: string;
  revision: number;
  action: string;
  actor: string;
  createdAt: string;
}

export interface ShareHistoryResponse {
  entries: ShareHistoryEntry[];
}

export interface ShareRollbackResponse {
  share: unknown;
}

export interface ConfigExportBundle {
  version?: number;
  exportedAt?: string;
  redactedSecrets?: string[];
  [key: string]: unknown;
}

export interface ConfigImportCounts {
  shares: number;
  jobs: number;
  alertRoutes: number;
  remoteMounts: number;
  userLinks: number;
  redactedSecrets?: string[];
}

export interface ConfigImportResponse {
  ok: boolean;
  summary: string;
  counts?: ConfigImportCounts;
  warnings?: string[];
}

export interface UserLinkResponse {
  shareUser: string;
  email: string;
}

export interface ShareAccountInfo {
  linked: boolean;
  shareUser?: string;
  email?: string;
}

export interface SelfPasswordResponse {
  ok: boolean;
  shareUser?: string;
}

function extractErrorMessage(payload: unknown, fallback: string): string {
  if (!payload) return fallback;
  if (typeof payload === 'string') return payload.trim() || fallback;
  if (typeof payload === 'object') {
    const obj = payload as Record<string, unknown>;
    if (typeof obj.detail === 'string' && obj.detail.trim()) return obj.detail;
    if (typeof obj.title === 'string' && obj.title.trim()) return obj.title;
    if (typeof obj.message === 'string' && obj.message.trim()) return obj.message;
    if (typeof obj.error === 'string' && obj.error.trim()) return obj.error;
  }
  return fallback;
}

async function requestJson<T>(url: string, init: RequestInit = {}): Promise<ApiResult<T>> {
  const headers = new Headers(init.headers);
  if (init.body !== undefined && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }
  if (!headers.has('Accept')) {
    headers.set('Accept', 'application/json');
  }

  try {
    const res = await fetch(url, {
      ...init,
      credentials: 'same-origin',
      headers,
    });

    const text = await res.text();
    let parsed: unknown = undefined;
    if (text) {
      try {
        parsed = JSON.parse(text);
      } catch {
        if (res.ok) return { status: res.status, error: 'The server returned invalid JSON.' };
        parsed = text;
      }
    }

    if (!res.ok) {
      return {
        status: res.status,
        error: extractErrorMessage(parsed, `HTTP ${res.status} ${res.statusText}`.trim()),
      };
    }

    return {
      status: res.status,
      data: parsed as T,
    };
  } catch (e) {
    return {
      status: 0,
      error: e instanceof Error ? e.message : String(e),
    };
  }
}

export function getRecoveryReadiness(): Promise<ApiResult<RecoveryReadiness>> {
  return requestJson<RecoveryReadiness>('/api/v1/recovery/readiness', { method: 'GET' });
}

export function listSnapshotFiles(
  shareName: string,
  snapName: string,
  path = '',
): Promise<ApiResult<SnapshotFilesResponse>> {
  const qs = path ? `?path=${encodeURIComponent(path)}` : '';
  return requestJson<SnapshotFilesResponse>(
    `/api/v1/shares/${encodeURIComponent(shareName)}/snapshots/${encodeURIComponent(snapName)}/files${qs}`,
    { method: 'GET' },
  );
}

export function restoreSnapshotFile(
  shareName: string,
  snapName: string,
  body: RestoreSnapshotFileRequest,
): Promise<ApiResult<RestoreSnapshotFileResponse>> {
  return requestJson<RestoreSnapshotFileResponse>(
    `/api/v1/shares/${encodeURIComponent(shareName)}/snapshots/${encodeURIComponent(snapName)}/restore`,
    {
      method: 'POST',
      body: JSON.stringify(body),
    },
  );
}

export function getSharePermWarnings(shareName: string): Promise<ApiResult<PermWarningsResponse>> {
  return requestJson<PermWarningsResponse>(
    `/api/v1/shares/${encodeURIComponent(shareName)}/perm-warnings`,
    { method: 'GET' },
  );
}

export function getShareHistory(shareName: string): Promise<ApiResult<ShareHistoryResponse>> {
  return requestJson<ShareHistoryResponse>(
    `/api/v1/shares/${encodeURIComponent(shareName)}/history`,
    { method: 'GET' },
  );
}

export function rollbackShareHistory(
  shareName: string,
  id: number,
): Promise<ApiResult<ShareRollbackResponse>> {
  return requestJson<ShareRollbackResponse>(
    `/api/v1/shares/${encodeURIComponent(shareName)}/history/${encodeURIComponent(String(id))}/rollback`,
    { method: 'POST' },
  );
}

export function exportConfigBundle(): Promise<ApiResult<ConfigExportBundle>> {
  return requestJson<ConfigExportBundle>('/api/v1/config/export', { method: 'GET' });
}

export function importConfigBundle(bundle: unknown): Promise<ApiResult<ConfigImportResponse>> {
  return requestJson<ConfigImportResponse>('/api/v1/config/import', {
    method: 'POST',
    body: JSON.stringify(bundle),
  });
}

export function linkUserEmail(name: string, email: string): Promise<ApiResult<UserLinkResponse>> {
  return requestJson<UserLinkResponse>(`/api/v1/users/${encodeURIComponent(name)}/link`, {
    method: 'PUT',
    body: JSON.stringify({ email }),
  });
}

export function unlinkUserEmail(name: string): Promise<ApiResult<{ ok: boolean }>> {
  return requestJson<{ ok: boolean }>(`/api/v1/users/${encodeURIComponent(name)}/link`, {
    method: 'DELETE',
  });
}

export function getMyShareAccount(): Promise<ApiResult<ShareAccountInfo>> {
  return requestJson<ShareAccountInfo>('/api/v1/me/share-account', { method: 'GET' });
}

export function setMyShareAccountPassword(password: string): Promise<ApiResult<SelfPasswordResponse>> {
  return requestJson<SelfPasswordResponse>('/api/v1/me/share-account/password', {
    method: 'PUT',
    body: JSON.stringify({ password }),
  });
}

// --- Browser & phone Web Push ---

export interface PushSubscriptionRecord {
  id: string;
  actor: string;
  endpoint: string;
  userAgent?: string;
  createdAt?: string;
}

export interface PushTestReport {
  sent: number;
  pruned: number;
  failed: number;
  detail?: string;
}

export function getVapidPublicKey(): Promise<ApiResult<{ publicKey: string }>> {
  return requestJson<{ publicKey: string }>('/api/v1/push/vapid-public-key', { method: 'GET' });
}

export function savePushSubscription(sub: PushSubscriptionJSON): Promise<ApiResult<PushSubscriptionRecord>> {
  return requestJson<PushSubscriptionRecord>('/api/v1/push/subscribe', {
    method: 'POST',
    body: JSON.stringify({
      endpoint: sub.endpoint,
      keys: { p256dh: sub.keys?.p256dh ?? '', auth: sub.keys?.auth ?? '' },
      userAgent: typeof navigator !== 'undefined' ? navigator.userAgent : undefined,
    }),
  });
}

export function deletePushSubscription(endpoint: string): Promise<ApiResult<{ ok: boolean; removed: boolean }>> {
  return requestJson<{ ok: boolean; removed: boolean }>('/api/v1/push/subscribe', {
    method: 'DELETE',
    body: JSON.stringify({ endpoint }),
  });
}

export function sendTestPush(): Promise<ApiResult<PushTestReport>> {
  return requestJson<PushTestReport>('/api/v1/push/test', { method: 'POST' });
}

// --- SSH pull backups: host key pinning and connection test ---

export interface SSHHostKeyEntry {
  host: string;
  port: number;
  keyType: string;
  publicKey: string;
  fingerprint: string;
  line: string;
  trusted: boolean;
}

export interface SSHHostKeyScanResponse {
  host: string;
  port: number;
  knownHostsPath?: string;
  keys: SSHHostKeyEntry[];
}

export interface SSHHostKeyTrustResponse {
  ok: boolean;
  knownHostsPath: string;
  key: SSHHostKeyEntry;
}

export interface SSHTestResult {
  ok: boolean;
  latencyMs: number;
  remoteReadable: boolean;
  detail: string;
}

export function scanSSHHostKey(sshHost: string, port: number): Promise<ApiResult<SSHHostKeyScanResponse>> {
  return requestJson<SSHHostKeyScanResponse>('/api/v1/backups/ssh/hostkey/scan', {
    method: 'POST',
    body: JSON.stringify({ sshHost, port }),
  });
}

export function trustSSHHostKey(
  sshHost: string,
  port: number,
  keyLine: string,
  fingerprint: string,
): Promise<ApiResult<SSHHostKeyTrustResponse>> {
  return requestJson<SSHHostKeyTrustResponse>('/api/v1/backups/ssh/hostkey/trust', {
    method: 'POST',
    body: JSON.stringify({ sshHost, port, keyLine, fingerprint }),
  });
}

export function testSSHConnection(body: {
  sshHost: string;
  port: number;
  remotePath: string;
  privateKeyPem?: string;
}): Promise<ApiResult<SSHTestResult>> {
  return requestJson<SSHTestResult>('/api/v1/backups/ssh/test', {
    method: 'POST',
    body: JSON.stringify(body),
  });
}
