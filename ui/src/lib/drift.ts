// Words for the Overview's "Drift detected" state and its re-apply action
// (POST /api/v1/shares/apply).

export interface ApplySharesResultLike {
  applied?: boolean;
  warnings?: string[] | null;
}

export function driftExplanation(admin: boolean): string {
  const what = 'The Samba and NFS files on this server no longer match the shares saved in Diskyard, so clients may see different shares or permissions than this console shows.';
  return admin
    ? `${what} Re-applying writes the saved shares back to those files.`
    : `${what} An administrator can re-apply the saved shares.`;
}

export function driftConfirmOptions(shareCount: number) {
  const shares = shareCount === 1 ? '1 saved share' : `${shareCount} saved shares`;
  return {
    title: 'Re-apply shares to Samba and NFS?',
    message:
      `Diskyard will rewrite its Samba include file and the NFS exports file from the ${shares}, ` +
      'check them, and reload Samba and NFS. Edits made by hand to those two files are replaced. ' +
      'Shares and users saved in Diskyard are not changed.',
    confirmLabel: 'Re-apply Shares',
    cancelLabel: 'Cancel',
    danger: false,
  };
}

/** What happened, after the overview was reloaded (`inSync` is its new state). */
export function formatApplySharesOutcome(
  res: ApplySharesResultLike | null | undefined,
  inSync: boolean,
): { ok: boolean; summary: string; warnings: string[] } {
  const warnings = (res?.warnings ?? []).map((w) => w.trim()).filter(Boolean);
  if (!res?.applied) {
    return { ok: false, summary: 'The shares were not applied.', warnings };
  }
  const noted = warnings.length === 0 ? '' : ` with ${warnings.length} ${warnings.length === 1 ? 'warning' : 'warnings'}`;
  if (!inSync) {
    return {
      ok: false,
      summary: `Shares re-applied${noted}, but the files still differ from the saved shares. Check the warnings and the server log.`,
      warnings,
    };
  }
  return { ok: warnings.length === 0, summary: `Shares re-applied${noted}. Samba and NFS now match the saved shares.`, warnings };
}
