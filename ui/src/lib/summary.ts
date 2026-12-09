// Plain-language summaries of who can reach a share.
import type { NFS, NFSClient, Share, SMB } from './types';

export function list(names: string[]): string {
  if (names.length <= 1) return names.join('');
  if (names.length <= 3) return names.slice(0, -1).join(', ') + ' and ' + names[names.length - 1];
  return `${names[0]}, ${names[1]} and ${names.length - 2} more`;
}

export interface Summary {
  on: boolean;
  main: string;
  detail: string;
}

export function smbSummary(smb: SMB): Summary {
  if (!smb.enabled) return { on: false, main: 'Off', detail: '' };
  const users = smb.users || {};
  const writers = Object.keys(users).filter((u) => users[u] === 'rw').sort();
  const readers = Object.keys(users).filter((u) => users[u] === 'ro').sort();
  const hidden = smb.browseable ? '' : 'Hidden from network browsing';
  if (smb.access === 'public') return { on: true, main: 'Everyone reads and writes', detail: hidden || 'No sign-in needed' };
  if (smb.access === 'secure') {
    const who = writers.length ? `${list(writers)} can write` : 'Nobody can write';
    return { on: true, main: 'Everyone reads', detail: [who, hidden].filter(Boolean).join('. ') };
  }
  if (!writers.length && !readers.length) return { on: true, main: 'Nobody yet', detail: ['No users chosen', hidden].filter(Boolean).join('. ') };
  const parts: string[] = [];
  if (writers.length) parts.push(`${list(writers)} can write`);
  if (readers.length) parts.push(`${list(readers)} can read`);
  return {
    on: true,
    main: `Only ${list([...writers, ...readers].sort())}`,
    detail: [parts.join(', '), hidden].filter(Boolean).join('. '),
  };
}

export function nfsSummary(nfs: NFS): Summary {
  if (!nfs.enabled) return { on: false, main: 'Off', detail: '' };
  const clients = nfs.clients || [];
  if (!clients.length) return { on: true, main: 'No hosts yet', detail: '' };
  const hosts = clients.map((c) => (c.host === '*' ? 'any host' : c.host));
  const ro = clients.filter((c) => c.readOnly).length;
  let detail = 'Read and write';
  if (ro === clients.length) detail = 'Read only';
  else if (ro > 0) detail = `${ro} read only, ${clients.length - ro} read and write`;
  return { on: true, main: list(hosts), detail };
}

export function blankShare(root: string): Share {
  return {
    name: '',
    path: root + '/',
    comment: '',
    smb: { enabled: true, browseable: true, access: 'private', users: {}, forceUser: '', forceGroup: '', createMask: '', directoryMask: '', recycleBin: false, timeMachine: false, timeMachineMaxGB: 0 },
    nfs: { enabled: false, clients: [], fsid: 0 },
  };
}

export const blankClient = (): NFSClient => ({ host: '', readOnly: false, squash: 'root', anonUid: null, anonGid: null, async: false });
