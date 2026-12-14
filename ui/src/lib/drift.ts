// Words for the Overview's "shares do not match" state and its fix
// (POST /api/v1/shares/apply).

export interface ApplySharesResultLike {
  applied?: boolean;
  warnings?: string[] | null;
}

export function driftExplanation(admin: boolean): string {
  const what = 'Shares on this server do not match what is saved here.';
  return admin ? what : `${what} An administrator can put them back.`;
}

export function driftConfirmOptions(shareCount: number) {
  const shares = shareCount === 1 ? '1 saved share' : `${shareCount} saved shares`;
  return {
    title: 'Put the saved shares back?',
    message:
      `Samba and NFS settings are rewritten from the ${shares}. ` +
      'Changes made by hand to those settings are replaced.',
    confirmLabel: 'Put them back',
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
    return { ok: false, summary: 'The shares were not put back.', warnings };
  }
  const noted = warnings.length === 0 ? '' : ` with ${warnings.length} ${warnings.length === 1 ? 'warning' : 'warnings'}`;
  if (!inSync) {
    return {
      ok: false,
      summary: `Shares put back${noted}, but the server still differs. Check the server log.`,
      warnings,
    };
  }
  return { ok: warnings.length === 0, summary: `Shares put back${noted}. They match again.`, warnings };
}
