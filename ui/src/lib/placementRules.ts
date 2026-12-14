// Logic for editing saved folder placement rules. The server is the
// authority; this only mirrors enough of its rules to explain a problem
// before a request is made, and to put a saved rule in plain words.

export const MIB = 1024 ** 2;
export const GIB = 1024 ** 3;

export type SizeUnit = 'GiB' | 'MiB';
export type Direction = 'off' | 'to_secondary' | 'to_primary';

export function unitFactor(unit: SizeUnit): number {
  return unit === 'GiB' ? GIB : MIB;
}

export function toBytes(value: number, unit: SizeUnit): number {
  return Math.round(value * unitFactor(unit));
}

// The unit a stored size reads best in: GiB when it is a whole number of
// them, MiB otherwise.
export function bestUnit(bytes: number): { value: number; unit: SizeUnit } {
  if (bytes > 0 && bytes % GIB === 0) return { value: bytes / GIB, unit: 'GiB' };
  return { value: bytes / MIB, unit: 'MiB' };
}

export const DIRECTION_CHOICES: { value: Direction; label: string }[] = [
  { value: 'off', label: 'Keep files where they land' },
  { value: 'to_secondary', label: 'Move finished files to the slower storage' },
  { value: 'to_primary', label: 'Bring files back to the fast storage when there is room' },
];

export function directionWords(direction: string): string {
  return DIRECTION_CHOICES.find((c) => c.value === direction)?.label ?? direction;
}

// A draft says what it is; nothing else about a rule may look applied.
export function stateWords(state: string): string {
  switch (state) {
    case 'draft':
      return 'Draft — not applied';
    case 'active':
      return 'Active';
    case 'paused':
      return 'Paused';
    case 'draining':
      return 'Draining';
    default:
      return state;
  }
}

export interface RuleForm {
  clientPath: string;
  primaryDirs: string[];
  secondaryDirs: string[];
  unit: SizeUnit;
  primaryReserve: number;
  secondaryReserve: number;
  recoveryTarget: number;
  direction: Direction;
}

export function emptyRuleForm(): RuleForm {
  return {
    clientPath: '',
    primaryDirs: [],
    secondaryDirs: [],
    unit: 'GiB',
    primaryReserve: 16,
    secondaryReserve: 16,
    recoveryTarget: 32,
    direction: 'off',
  };
}

// A saved rule read back into the form.
export function ruleToForm(rule: {
  clientPath?: string;
  primary?: { directories?: string[] | null; reserveBytes?: number } | null;
  secondary?: { directories?: string[] | null; reserveBytes?: number } | null;
  direction?: string;
  recoveryTargetBytes?: number;
}): RuleForm {
  const p = bestUnit(rule.primary?.reserveBytes ?? 0);
  const s = bestUnit(rule.secondary?.reserveBytes ?? 0);
  const r = bestUnit(rule.recoveryTargetBytes ?? 0);
  const unit: SizeUnit = p.unit === 'GiB' || s.unit === 'GiB' || r.unit === 'GiB' ? 'GiB' : 'MiB';
  const f = unitFactor(unit);
  return {
    clientPath: rule.clientPath ?? '',
    primaryDirs: [...(rule.primary?.directories ?? [])],
    secondaryDirs: [...(rule.secondary?.directories ?? [])],
    unit,
    primaryReserve: (rule.primary?.reserveBytes ?? 0) / f,
    secondaryReserve: (rule.secondary?.reserveBytes ?? 0) / f,
    recoveryTarget: (rule.recoveryTargetBytes ?? 0) / f,
    direction: (['off', 'to_secondary', 'to_primary'].includes(rule.direction ?? '') ? rule.direction : 'off') as Direction,
  };
}

function isAbsolute(p: string): boolean {
  return p.startsWith('/');
}

function nested(a: string, b: string): boolean {
  return a === b || a.startsWith(b + '/') || b.startsWith(a + '/');
}

export function validateRuleForm(form: RuleForm): string[] {
  const errors: string[] = [];
  const path = form.clientPath.trim();
  if (!path) errors.push('The folder path is required.');
  else if (!isAbsolute(path) || path === '/') errors.push('The folder path must be a full path below a share root.');

  const primary = form.primaryDirs.map((d) => d.trim()).filter(Boolean);
  const secondary = form.secondaryDirs.map((d) => d.trim()).filter(Boolean);
  if (primary.length === 0) errors.push('Choose at least one primary directory.');
  if (form.direction !== 'off' && secondary.length === 0) {
    errors.push('Moving files needs a second storage location. Choose a secondary directory or keep movement off.');
  }

  const all = [path, ...primary, ...secondary].filter(Boolean);
  for (const p of all) {
    if (!isAbsolute(p) || p === '/') errors.push(`${p || '(empty)'} is not a full directory path.`);
  }
  for (let i = 0; i < all.length; i++) {
    for (let j = i + 1; j < all.length; j++) {
      if (nested(all[i], all[j])) errors.push(`${all[i]} and ${all[j]} are the same folder or inside one another.`);
    }
  }

  const primaryBytes = toBytes(form.primaryReserve, form.unit);
  if (Number.isNaN(primaryBytes) || primaryBytes < 0) errors.push('The primary reserve must be a number.');
  if (secondary.length && primaryBytes <= 0) errors.push('Each location needs a reserve above zero.');
  const secondaryBytes = toBytes(form.secondaryReserve, form.unit);
  if (secondary.length && secondaryBytes <= 0) errors.push('Each location needs a reserve above zero.');
  if (form.direction === 'to_primary' && toBytes(form.recoveryTarget, form.unit) <= primaryBytes) {
    errors.push('The recovery target must leave more free space than the reserve.');
  }
  return [...new Set(errors)];
}

// The request body for POST/PUT: the rule exactly as the API takes it.
export function buildRuleFormBody(form: RuleForm): { body: Record<string, unknown> | null; errors: string[] } {
  const errors = validateRuleForm(form);
  if (errors.length) return { body: null, errors };
  const primary = form.primaryDirs.map((d) => d.trim()).filter(Boolean);
  const secondary = form.secondaryDirs.map((d) => d.trim()).filter(Boolean);
  const body: Record<string, unknown> = {
    clientPath: form.clientPath.trim(),
    primary: { directories: primary, reserveBytes: toBytes(form.primaryReserve, form.unit) },
    direction: form.direction,
  };
  if (secondary.length) {
    body.secondary = { directories: secondary, reserveBytes: toBytes(form.secondaryReserve, form.unit) };
  }
  if (form.direction === 'to_primary') {
    body.recoveryTargetBytes = toBytes(form.recoveryTarget, form.unit);
  }
  return { body, errors: [] };
}

// --- operating saved rules: what each state offers, and what the plan-based
// actions ask the server to do ---

export type RuleAction =
  | 'activate'
  | 'edit'
  | 'preview'
  | 'delete'
  | 'move'
  | 'pause'
  | 'resume'
  | 'drain'
  | 'detach';

// The actions a state offers. This mirrors the server's state machine
// exactly: move needs active, drain needs active or paused, detach needs
// active, paused or draining. An unknown state offers nothing — the server
// is the authority and the UI never guesses.
export function rowActions(state: string): RuleAction[] {
  switch (state) {
    case 'draft':
      return ['activate', 'edit', 'preview', 'delete'];
    case 'active':
      return ['move', 'pause', 'drain', 'detach', 'preview'];
    case 'paused':
      return ['resume', 'drain', 'detach', 'preview'];
    case 'draining':
      return ['detach', 'preview'];
    default:
      return [];
  }
}

// The shares a folder's client path touches: the share at the path itself
// and any share inside it. This mirrors the server's own gate — closing the
// folder disconnects the clients of every share at or under it.
export function affectedShares<T extends { path: string }>(shares: T[], clientPath: string): T[] {
  return shares.filter((s) => s.path === clientPath || s.path.startsWith(clientPath + '/'));
}

// The two drain choices, each naming the directories it keeps.
export function drainChoices(rule: {
  primary?: { directories?: string[] | null } | null;
  secondary?: { directories?: string[] | null } | null;
}): { value: 'primary' | 'secondary'; label: string }[] {
  return [
    {
      value: 'primary',
      label: `Keep new files on the primary storage (${(rule.primary?.directories ?? []).join(', ') || 'no directory'})`,
    },
    {
      value: 'secondary',
      label: `Keep new files on the secondary storage (${(rule.secondary?.directories ?? []).join(', ') || 'no directory'})`,
    },
  ];
}

// The words for a draining row: which tier keeps receiving new files.
export function keepTierWords(
  rule: { primary?: { directories?: string[] | null } | null; secondary?: { directories?: string[] | null } | null },
  keepTier: string,
): string {
  const dirs = keepTier === 'secondary' ? rule.secondary?.directories : rule.primary?.directories;
  const where = (dirs ?? []).join(', ');
  return where ? `New files keep landing on ${where}.` : '';
}

// Plan request bodies for the three plan-based actions. The server loads
// the saved rule from its own records, so the body carries only the id, the
// revision it was read at, and what the action itself takes.
type RuleRef = { id: string; revision: number };

export function movePlanBody(rec: RuleRef, stopNfsv3: boolean) {
  return {
    kind: 'placement' as const,
    action: 'move' as const,
    placement: {
      ruleId: rec.id,
      revision: rec.revision,
      disconnectClients: true,
      ...(stopNfsv3 ? { stopNfsv3Exports: true } : {}),
    },
  };
}

export function drainPlanBody(rec: RuleRef, keepTier: 'primary' | 'secondary') {
  return {
    kind: 'placement' as const,
    action: 'drain' as const,
    placement: { ruleId: rec.id, revision: rec.revision, keepTier },
  };
}

export function detachPlanBody(rec: RuleRef) {
  return {
    kind: 'placement' as const,
    action: 'detach' as const,
    placement: { ruleId: rec.id, revision: rec.revision },
  };
}

// openapi-fetch attaches the HTTP response to its result; a 409 from a
// plan or execute call means the rule changed since the row was read.
export function isStale(res: unknown): boolean {
  const r = res as { response?: { status?: number } } | undefined;
  return r?.response?.status === 409;
}
