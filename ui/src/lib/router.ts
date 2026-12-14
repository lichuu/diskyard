export type Section = 'overview' | 'shares' | 'storage' | 'protection' | 'system';

export type SharesTab = 'shares' | 'users' | 'folders';
export type StorageTab = 'pools' | 'remotes' | 'folders';
export type ProtectionTab = 'jobs' | 'snapshots' | 'cloud';
export type SystemTab = 'config' | 'access' | 'alerts' | 'keys' | 'audit';

export type AppRoute =
  | { section: 'overview'; tab: null }
  | { section: 'shares'; tab: SharesTab }
  | { section: 'storage'; tab: StorageTab }
  | { section: 'protection'; tab: ProtectionTab }
  | { section: 'system'; tab: SystemTab };

const VALID_SECTIONS: ReadonlySet<Section> = new Set([
  'overview',
  'shares',
  'storage',
  'protection',
  'system',
]);

const VALID_TABS: Record<Exclude<Section, 'overview'>, readonly string[]> = {
  shares: ['shares', 'users', 'folders'],
  storage: ['pools', 'remotes', 'folders'],
  protection: ['jobs', 'snapshots', 'cloud'],
  system: ['config', 'access', 'alerts', 'keys', 'audit'],
};

const ADMIN_ONLY_TABS: ReadonlySet<string> = new Set(['system/config', 'system/keys']);

export function defaultTabFor(section: Section, isAdmin = true): string | null {
  switch (section) {
    case 'overview':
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
  const canonicalDefault = defaultTabFor(route.section, true);
  if (route.tab === canonicalDefault) {
    return `#/${route.section}`;
  }
  return `#/${route.section}/${route.tab}`;
}

export function routesEqual(a: AppRoute, b: AppRoute): boolean {
  return a.section === b.section && a.tab === b.tab;
}

export function makeRoute(section: Section, tab?: string | null, isAdmin = true): AppRoute {
  if (section === 'overview') {
    return { section: 'overview', tab: null };
  }
  const allowed = VALID_TABS[section];
  const resolvedTab = tab && allowed.includes(tab)
    ? tab
    : (defaultTabFor(section, isAdmin) as string);
  return enforceRouteAccess({ section, tab: resolvedTab } as AppRoute, isAdmin);
}
