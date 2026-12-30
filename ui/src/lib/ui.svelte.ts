// Reactive Svelte 5 UI feedback primitives: Toasts & Accessible Confirm Dialog.
import type { Reveal } from './attention';

export type ToastKind = 'ok' | 'bad' | 'warn' | 'info';

export interface ToastItem {
  id: number;
  kind: ToastKind;
  message: string;
}

export interface ConfirmOptions {
  title: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
  danger?: boolean;
}

interface PendingConfirm extends ConfirmOptions {
  resolve: (accepted: boolean) => void;
}

let nextToastId = 1;
const toastTimers = new Map<number, ReturnType<typeof setTimeout>>();

export const uiState = $state<{
  toasts: ToastItem[];
  confirm: PendingConfirm | null;
  /** What a link asked its page to open and scroll to. */
  reveal: Reveal | null;
}>({
  toasts: [],
  confirm: null,
  reveal: null,
});

export function dismissToast(id: number): void {
  const timer = toastTimers.get(id);
  if (timer) {
    clearTimeout(timer);
    toastTimers.delete(id);
  }
  uiState.toasts = uiState.toasts.filter((t) => t.id !== id);
}

export function pushToast(kind: ToastKind, message: string, durationMs = 4500): number {
  const text = message.trim();
  if (!text) return 0;
  const id = nextToastId++;
  uiState.toasts = [...uiState.toasts.slice(-4), { id, kind, message: text }];
  if (durationMs > 0) {
    const timer = setTimeout(() => dismissToast(id), durationMs);
    toastTimers.set(id, timer);
  }
  return id;
}

export const toast = {
  ok: (message: string, durationMs = 4000) => pushToast('ok', message, durationMs),
  err: (message: string, durationMs = 6500) => pushToast('bad', message, durationMs),
  warn: (message: string, durationMs = 5500) => pushToast('warn', message, durationMs),
  info: (message: string, durationMs = 4000) => pushToast('info', message, durationMs),
};

export function confirmAction(options: ConfirmOptions): Promise<boolean> {
  // If a prior confirm is somehow open, safely cancel it before opening the next.
  if (uiState.confirm) {
    uiState.confirm.resolve(false);
  }
  return new Promise<boolean>((resolve) => {
    uiState.confirm = {
      confirmLabel: options.danger ? 'Delete' : 'Confirm',
      cancelLabel: 'Cancel',
      danger: false,
      ...options,
      resolve,
    };
  });
}

export function resolveConfirm(accepted: boolean): void {
  const current = uiState.confirm;
  if (!current) return;
  uiState.confirm = null;
  current.resolve(accepted);
}

// Keep a form and the values it submitted still until the request finishes.
export function submitOnce(submit: (event: SubmitEvent) => Promise<void>) {
  return async (event: SubmitEvent) => {
    event.preventDefault();
    const form = event.currentTarget as HTMLFormElement;
    if (form.inert) return;
    form.inert = true;
    try {
      await submit(event);
    } finally {
      form.inert = false;
    }
  };
}
