// A read repeated by a timer or a live event can take longer than the time
// between two of them. So an answer is dropped only when a newer one has been
// answered already, not when a newer one has merely been asked for.
export function answerOrder() {
  let asked = 0;
  let shown = 0;
  return {
    /** Call when asking; call the result when the answer is in: may it be shown? */
    ask(): () => boolean {
      const n = ++asked;
      return () => {
        if (n < shown) return false;
        shown = n;
        return true;
      };
    },
    /** Drops every answer still on its way. */
    forget(): void {
      shown = ++asked;
    },
  };
}
