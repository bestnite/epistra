import { mount } from 'svelte';
import './app.css';
import App from './App.svelte';
import { router } from '$lib/router.svelte';
import { i18n } from '$lib/i18n/index.svelte';

// Suppress the browser context menu; message rows provide their own.
window.addEventListener('contextmenu', (event) => {
  event.preventDefault();
});

async function start(): Promise<void> {
  await i18n.init();
  router.start();
  const target = document.getElementById('app');
  if (target) {
    mount(App, { target });
  }
}

void start();
