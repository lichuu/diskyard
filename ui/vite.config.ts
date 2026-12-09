import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { help } from './help';

// The build goes straight into the directory the Go binary embeds. File names
// are fixed, not hashed: the service worker lists them, and the binary is the
// unit of release, so there is no stale-cache problem for hashes to solve.
export default defineConfig({
  base: './',
  plugins: [svelte(), help(new URL('../docs', import.meta.url).pathname)],
  build: {
    outDir: '../internal/web/static',
    emptyOutDir: true,
    modulePreload: { polyfill: false },
    rollupOptions: {
      output: { entryFileNames: 'app.js', chunkFileNames: '[name].js', assetFileNames: '[name][extname]' },
    },
  },
  // "npm run dev" serves the UI with hot reload and sends the API to "make dev".
  server: { proxy: { '/api': 'http://127.0.0.1:8480' } },
});
