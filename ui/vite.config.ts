import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { cleanOutDir } from './clean-out-dir.mjs';
import docsPlugin from './vite-plugin-docs.mjs';

export default defineConfig({
  plugins: [svelte(), docsPlugin(), cleanOutDir(['placeholder.txt'])],
  build: {
    outDir: '../internal/web/static',
    // The folder holds placeholder.txt, which git tracks; cleanOutDir
    // removes the rest.
    emptyOutDir: false,
  },
  server: {
    proxy: {
      '/api': 'http://127.0.0.1:8480',
    },
  },
});
