export type Section = 'overview' | 'shares' | 'storage' | 'protection' | 'system' | 'docs';

export type SharesTab = 'shares' | 'users' | 'folders';
export type StorageTab = 'pools' | 'remotes' | 'folders';
export type ProtectionTab = 'jobs' | 'snapshots' | 'cloud';
export type SystemTab = 'config' | 'access' | 'alerts' | 'keys' | 'audit';

export type AppRoute =
  | { section: 'overview'; tab: null }
  | { section: 'shares'; tab: SharesTab }
  | { section: 'storage'; tab: StorageTab }
  | { section: 'protection'; tab: ProtectionTab }
  | { section: 'system'; tab: SystemTab }
  // tab is the docs page ('' or null: the index), anchor a heading on it.
  | { section: 'docs'; tab: string | null; anchor?: string | null };

const VALID_SECTIONS: ReadonlySet<Section> = new Set([
  'overview',
  'shares',
  'storage',
  'protection',
  'system',
  'docs',
]);

const VALID_TABS: Record<Exclude<Section, 'overview' | 'docs'>, readonly string[]> = {
  shares: ['shares', 'users', 'folders'],
  storage: ['pools', 'remotes', 'folders'],
  protection: ['jobs', 'snapshots', 'cloud'],
  system: ['config', 'access', 'alerts', 'keys', 'audit'],
};

const ADMIN_ONLY_TABS: ReadonlySet<string> = new Set(['system/config', 'system/keys']);

export function defaultTabFor(section: Section, isAdmin = true): string | null {
  switch (section) {
    case 'overview':
    case 'docs':
      return null;
    case 'shares':
      return 'shares';
    case 'storage':
      return 'pools';
    case 'protection':
      return 'jobs';
    case 'system':
      return isAdmin ? 'config' : 'access';
  }
}

export function isRouteAllowed(route: AppRoute, isAdmin: boolean): boolean {
  if (isAdmin) return true;
  if (!route.tab) return true;
  return !ADMIN_ONLY_TABS.has(`${route.section}/${route.tab}`);
}

export function enforceRouteAccess(route: AppRoute, isAdmin: boolean): AppRoute {
  if (isRouteAllowed(route, isAdmin)) return route;
  if (route.section === 'system') {
    return { section: 'system', tab: 'access' };
  }
  return { section: 'overview', tab: null };
}

export function parseHash(hash: string, opts: { isAdmin?: boolean } = {}): AppRoute {
  const isAdmin = opts.isAdmin ?? true;
  const cleaned = (hash || '')
    .replace(/^#/, '')
    .split('?')[0]
    .replace(/^\/+|\/+$/g, '')
    .toLowerCase();

  if (!cleaned) {
    return { section: 'overview', tab: null };
  }

  const parts = cleaned.split('/').filter(Boolean);
  const sec = parts[0] as Section;
  if (!VALID_SECTIONS.has(sec)) {
    return { section: 'overview', tab: null };
  }

  if (sec === 'overview') {
    return { section: 'overview', tab: null };
  }

  if (sec === 'docs') {
    return docsRoute(parts[1], parts[2]);
  }

  const rawTab = parts[1];
  const allowed = VALID_TABS[sec];
  const resolvedTab = rawTab && allowed.includes(rawTab)
    ? rawTab
    : (defaultTabFor(sec, isAdmin) as string);

  return enforceRouteAccess({ section: sec, tab: resolvedTab } as AppRoute, isAdmin);
}

export function formatHash(route: AppRoute): string {
  if (route.section === 'overview') {
    return '#/overview';
  }
  if (route.section === 'docs') {
    if (!route.tab) return '#/docs';
    return route.anchor ? `#/docs/${route.tab}/${route.anchor}` : `#/docs/${route.tab}`;
  }
  const canonicalDefault = defaultTabFor(route.section, true);
  if (route.tab === canonicalDefault) {
    return `#/${route.section}`;
  }
  return `#/${route.section}/${route.tab}`;
}

export function routesEqual(a: AppRoute, b: AppRoute): boolean {
  const anchorOf = (r: AppRoute) => (r.section === 'docs' ? r.anchor ?? null : null);
  return a.section === b.section && a.tab === b.tab && anchorOf(a) === anchorOf(b);
}

// A docs page and heading are names of lower-case letters, digits and
// hyphens; anything else is the index or the page's top. Whether the page
// exists is for the docs view to say.
const DOCS_NAME = /^[a-z0-9][a-z0-9-]*$/;

function docsRoute(page?: string | null, anchor?: string | null): AppRoute {
  const tab = page && DOCS_NAME.test(page) ? page : null;
  return { section: 'docs', tab, anchor: tab && anchor && DOCS_NAME.test(anchor) ? anchor : null };
}

export function makeRoute(section: Section, tab?: string | null, isAdmin = true, anchor?: string | null): AppRoute {
  if (section === 'overview') {
    return { section: 'overview', tab: null };
  }
  if (section === 'docs') {
    return docsRoute(tab, anchor);
  }
  const allowed = VALID_TABS[section];
  const resolvedTab = tab && allowed.includes(tab)
    ? tab
    : (defaultTabFor(section, isAdmin) as string);
  return enforceRouteAccess({ section, tab: resolvedTab } as AppRoute, isAdmin);
}
