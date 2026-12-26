// One place that knows which forms hold unsaved edits. Leaving a page or tab,
// closing an editor and closing the browser tab all ask through it.
import { DirtyRegistry, formatUnsavedConfirm } from './dirtyState';
import { confirmAction } from './ui.svelte';

const registry = new DirtyRegistry();

export function setDirty(id: string, dirty: boolean, label: string, onDiscard?: () => void): void {
  registry.set(id, dirty, label, onDiscard);
}

export function clearDirty(id: string): void {
  registry.clear(id);
}

export function clearAllDirty(): void {
  registry.clearAll();
}

export function hasUnsavedEdits(): boolean {
  return registry.has();
}

/**
 * Resolves true when nothing matching `ids` (default: any form) is dirty, or
 * the user agreed to throw the edits away; their discard callbacks have run.
 */
export async function confirmDiscard(ids?: readonly string[]): Promise<boolean> {
  if (!registry.has(ids)) return true;
  const accepted = await confirmAction(formatUnsavedConfirm(registry.labels(ids)));
  if (accepted) registry.discard(ids);
  return accepted;
}

export function installBeforeUnloadGuard(): () => void {
  const handler = (e: BeforeUnloadEvent) => {
    if (!registry.has()) return;
    e.preventDefault();
    e.returnValue = '';
  };
  window.addEventListener('beforeunload', handler);
  return () => window.removeEventListener('beforeunload', handler);
}

export interface TrackDirtyParams {
  id: string;
  label: string;
  onDiscard?: () => void;
}

/**
 * `<form use:trackDirty={{ id, label }}>`: typing in or changing any field
 * marks the form dirty until it goes away or its owner calls clearDirty(id)
 * after saving.
 */
export function trackDirty(node: HTMLElement, params: TrackDirtyParams) {
  let current = params;
  const mark = () => setDirty(current.id, true, current.label, current.onDiscard);
  node.addEventListener('input', mark);
  node.addEventListener('change', mark);
  return {
    update(next: TrackDirtyParams) {
      if (next.id !== current.id) clearDirty(current.id);
      current = next;
    },
    destroy() {
      node.removeEventListener('input', mark);
      node.removeEventListener('change', mark);
      clearDirty(current.id);
    },
  };
}
