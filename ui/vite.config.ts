import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import docsPlugin from './vite-plugin-docs.mjs';

export default defineConfig({
  plugins: [svelte(), docsPlugin()],
  build: {
    outDir: '../internal/web/static',
    emptyOutDir: false,
  },
  server: {
    proxy: {
      '/api': 'http://127.0.0.1:8480',
    },
  },
});
