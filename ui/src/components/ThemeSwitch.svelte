<script lang="ts">
  // One button that steps through the three choices; its name says which is on.
  const order: Theme[] = ['system', 'light', 'dark'];
  const names: Record<Theme, string> = { system: 'System', light: 'Light', dark: 'Dark' };
  let theme = $state<Theme>(window.diskyardTheme?.get() ?? 'system');

  // Something else (the Go to box) may change the theme too.
  $effect(() => {
    const changed = () => (theme = window.diskyardTheme?.get() ?? 'system');
    addEventListener('diskyard-theme', changed);
    return () => removeEventListener('diskyard-theme', changed);
  });

  function next() {
    theme = order[(order.indexOf(theme) + 1) % order.length];
    window.diskyardTheme?.set(theme);
  }
</script>

<button class="btn quiet theme" type="button" onclick={next} aria-label={`Theme: ${names[theme]}`} title="Change theme">
  <span class="glyph {theme}" aria-hidden="true"></span><span class="name">{names[theme]}</span>
</button>
