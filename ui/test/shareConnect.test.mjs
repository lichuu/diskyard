import test from 'node:test';
import assert from 'node:assert/strict';
import { shareConnectAddresses } from '../src/lib/shareConnect.ts';

const share = (name, path, smb, nfs) => ({ name, path, smb: { enabled: smb }, nfs: { enabled: nfs } });

test('SMB and NFS addresses use the host the browser reached the console on', () => {
  assert.deepEqual(shareConnectAddresses(share('media', '/srv/media', true, true), 'nas.local'), [
    { id: 'windows', label: 'Windows', address: '\\\\nas.local\\media' },
    { id: 'smb', label: 'Mac / Linux', address: 'smb://nas.local/media' },
    { id: 'nfs', label: 'NFS', address: 'nas.local:/srv/media' },
  ]);
  assert.deepEqual(shareConnectAddresses(share('family', '/mnt/tank/family', true, false), '192.168.1.50'), [
    { id: 'windows', label: 'Windows', address: '\\\\192.168.1.50\\family' },
    { id: 'smb', label: 'Mac / Linux', address: 'smb://192.168.1.50/family' },
  ]);
  assert.deepEqual(shareConnectAddresses(share('off', '/srv/off', false, false), 'nas.local'), []);
});

test('IPv6 hosts are bracketed in URLs and spelled the Windows way in UNC paths', () => {
  assert.deepEqual(shareConnectAddresses(share('media', '/srv/media', true, true), '[fd00::5]'), [
    { id: 'windows', label: 'Windows', address: '\\\\fd00--5.ipv6-literal.net\\media' },
    { id: 'smb', label: 'Mac / Linux', address: 'smb://[fd00::5]/media' },
    { id: 'nfs', label: 'NFS', address: '[fd00::5]:/srv/media' },
  ]);
});

test('share names are escaped in smb:// URLs only', () => {
  const [win, smb] = shareConnectAddresses(share('Family Photos', '/srv/p', true, false), 'nas');
  assert.equal(win.address, '\\\\nas\\Family Photos');
  assert.equal(smb.address, 'smb://nas/Family%20Photos');
});
