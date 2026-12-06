// Set up by public/theme.js before the app loads.
type Theme = 'system' | 'light' | 'dark';
interface Window {
  diskyardTheme?: { get(): Theme; set(t: Theme): void };
}
