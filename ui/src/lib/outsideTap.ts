const OWN = [
  '[data-popover-content]',
  '[data-popover-trigger]',
  '[data-dropdown-menu-content]',
  '[data-dropdown-menu-trigger]',
  'details.more',
].join(',');

/**
 * Closes an open panel or menu when a touch outside it ends. The usual way
 * waits for the tap's click, and Safari on iPhone and iPad sends none for a tap
 * on plain page. A drag that scrolls the page ends in pointercancel and closes
 * nothing. Returns the cleanup, so an $effect can return it.
 */
export function onOutsideTap(close: () => void): () => void {
  let tap: number | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;

  const down = (e: PointerEvent) => {
    const outside = e.target instanceof Element && !e.target.closest(OWN);
    tap = e.pointerType === 'touch' && e.isPrimary && outside ? e.pointerId : null;
  };
  const up = (e: PointerEvent) => {
    if (e.pointerId !== tap) return;
    tap = null;
    // A moment later, so that a click that does come still meets the open menu
    // and not what is under it.
    timer = setTimeout(close, 100);
  };
  const cancel = () => {
    tap = null;
  };

  window.addEventListener('pointerdown', down, true);
  window.addEventListener('pointerup', up, true);
  window.addEventListener('pointercancel', cancel, true);
  return () => {
    clearTimeout(timer);
    window.removeEventListener('pointerdown', down, true);
    window.removeEventListener('pointerup', up, true);
    window.removeEventListener('pointercancel', cancel, true);
  };
}
