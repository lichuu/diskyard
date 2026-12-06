import { mount } from 'svelte';
import App from './App.svelte';

mount(App, { target: document.getElementById('app')! });

// The service worker only makes the installed app open while offline; see sw.js.
if ('serviceWorker' in navigator && !import.meta.env.DEV) {
  navigator.serviceWorker.register('sw.js').catch(() => {
    // the page works the same without it
  });
}
