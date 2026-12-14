// The addresses a client types to reach a share, built from the host name the
// browser used to reach this console (window.location.hostname).

export interface ShareConnectInput {
  name: string;
  path: string;
  smb: { enabled: boolean };
  nfs: { enabled: boolean };
}

export interface ShareConnectAddress {
  id: 'windows' | 'smb' | 'nfs';
  label: string;
  address: string;
}

export function shareConnectAddresses(share: ShareConnectInput, hostname: string): ShareConnectAddress[] {
  const bare = (hostname || '').trim().replace(/^\[|\]$/g, '') || 'localhost';
  const ipv6 = bare.includes(':');
  const urlHost = ipv6 ? `[${bare}]` : bare;
  // A Windows UNC path cannot hold ':'; Windows spells IPv6 literals this way.
  const uncHost = ipv6 ? `${bare.replace(/:/g, '-').replace(/%/g, 's')}.ipv6-literal.net` : bare;
  const out: ShareConnectAddress[] = [];
  if (share.smb.enabled) {
    out.push({ id: 'windows', label: 'Windows', address: `\\\\${uncHost}\\${share.name}` });
    out.push({ id: 'smb', label: 'Mac / Linux', address: `smb://${urlHost}/${encodeURIComponent(share.name)}` });
  }
  if (share.nfs.enabled) {
    out.push({ id: 'nfs', label: 'NFS', address: `${urlHost}:${share.path}` });
  }
  return out;
}

/**
 * Splits a share's addresses into the one the reader most likely needs (the
 * Windows path on Windows, the smb:// address elsewhere, NFS when it is the
 * only one) and the others.
 */
export function splitAddresses(
  addresses: ShareConnectAddress[],
  userAgent: string,
): { main: ShareConnectAddress | null; others: ShareConnectAddress[] } {
  const want = /windows/i.test(userAgent || '') ? 'windows' : 'smb';
  const main = addresses.find((a) => a.id === want) ?? addresses[0] ?? null;
  return { main, others: addresses.filter((a) => a !== main) };
}

/**
 * Copies text to the clipboard. navigator.clipboard exists only on HTTPS or
 * localhost, and a NAS console is often plain HTTP, so fall back to a hidden
 * text area and the copy command.
 */
export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to the copy command
  }
  const area = document.createElement('textarea');
  area.value = text;
  area.setAttribute('readonly', '');
  area.style.position = 'fixed';
  area.style.opacity = '0';
  document.body.appendChild(area);
  area.select();
  try {
    return document.execCommand('copy');
  } catch {
    return false;
  } finally {
    area.remove();
  }
}
