// Browsing folders one level at a time: GET /api/v1/folders lists the share
// roots' children without a path and a folder's children with one.

export interface FolderCrumb {
  label: string;
  path: string;
}

function cleanPath(p: string): string {
  return (p || '').trim().replace(/\/+$/, '');
}

function matchingRoot(path: string, roots: ReadonlyArray<string>): string {
  let best = '';
  for (const r of roots) {
    const cr = cleanPath(r);
    if (cr && (path === cr || path.startsWith(`${cr}/`)) && cr.length > best.length) best = cr;
  }
  return best;
}

/** "Share roots" › /mnt/tank › family › photos, each crumb browsable. */
export function folderBreadcrumbs(currentPath: string, roots: ReadonlyArray<string>): FolderCrumb[] {
  const crumbs: FolderCrumb[] = [{ label: 'Share roots', path: '' }];
  const target = cleanPath(currentPath);
  if (!target) return crumbs;
  const root = matchingRoot(target, roots);
  if (!root || target === root) return [...crumbs, { label: target, path: target }];
  let acc = root;
  target
    .slice(root.length + 1)
    .split('/')
    .filter(Boolean)
    .forEach((part, i) => {
      acc = `${acc}/${part}`;
      crumbs.push({ label: i === 0 ? acc : part, path: acc });
    });
  return crumbs;
}

/** One level up, or '' (the share roots) from a root's direct child. */
export function parentFolderPath(currentPath: string, roots: ReadonlyArray<string>): string {
  const target = cleanPath(currentPath);
  const root = matchingRoot(target, roots);
  if (!target || !root) return '';
  const parent = target.slice(0, target.lastIndexOf('/'));
  return parent.length > root.length ? parent : '';
}
