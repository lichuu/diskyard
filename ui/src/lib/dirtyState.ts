// Which forms hold unsaved edits. Pure so it can be unit tested; the Svelte
// wiring (confirm dialog, beforeunload, the form action) is in dirty.svelte.ts.

export interface UnsavedConfirmOptions {
  title: string;
  message: string;
  confirmLabel: string;
  cancelLabel: string;
  danger: boolean;
}

interface Entry {
  label: string;
  /** Throws the edits away, e.g. closes the editor, when the user discards. */
  onDiscard?: () => void;
}

export class DirtyRegistry {
  private entries = new Map<string, Entry>();

  set(id: string, dirty: boolean, label: string, onDiscard?: () => void): void {
    if (dirty) this.entries.set(id, { label, onDiscard });
    else this.entries.delete(id);
  }

  clear(id: string): void {
    this.entries.delete(id);
  }

  clearAll(): void {
    this.entries.clear();
  }

  /** The dirty ids among `ids`, or all dirty ids when `ids` is omitted. */
  private match(ids?: readonly string[]): string[] {
    const all = Array.from(this.entries.keys());
    return ids ? all.filter((id) => ids.includes(id)) : all;
  }

  has(ids?: readonly string[]): boolean {
    return this.match(ids).length > 0;
  }

  labels(ids?: readonly string[]): string[] {
    return this.match(ids).map((id) => this.entries.get(id)!.label);
  }

  /** Forgets the matching entries and runs their discard callbacks. */
  discard(ids?: readonly string[]): void {
    for (const id of this.match(ids)) {
      const entry = this.entries.get(id)!;
      this.entries.delete(id);
      entry.onDiscard?.();
    }
  }
}

export function formatUnsavedConfirm(labels: readonly string[]): UnsavedConfirmOptions {
  const unique = Array.from(new Set(labels.map((s) => s.trim()).filter(Boolean)));
  const where = unique.length === 0 ? '' : ` in ${unique.join(', ')}`;
  return {
    title: 'Discard unsaved changes?',
    message: `You have unsaved changes${where}. If you leave now, they are lost.`,
    confirmLabel: 'Discard Changes',
    cancelLabel: 'Keep Editing',
    danger: true,
  };
}
