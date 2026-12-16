import { readdirSync, rmSync } from 'node:fs';
import { join, resolve } from 'node:path';

// emptyDir removes everything in dir except the names in keep.
export function emptyDir(dir, keep) {
  let names;
  try {
    names = readdirSync(dir);
  } catch (e) {
    if (e.code === 'ENOENT') return;
    throw e;
  }
  for (const name of names) {
    if (!keep.includes(name)) rmSync(join(dir, name), { recursive: true, force: true });
  }
}

// cleanOutDir is a Vite plugin for an outDir that also holds tracked files:
// a build starts from those files alone, so the files of earlier builds are
// not embedded in the binary beside the new ones.
export function cleanOutDir(keep) {
  let outDir = '';
  return {
    name: 'diskyard-clean-out-dir',
    apply: 'build',
    configResolved(config) {
      if (!config.build.emptyOutDir) outDir = resolve(config.root, config.build.outDir);
    },
    buildStart() {
      if (outDir) emptyDir(outDir, keep);
    },
  };
}
