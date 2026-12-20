import { mount } from 'svelte';
import './app.css';
import App from './App.svelte';
import { router } from '$lib/router.svelte';

// Suppress the browser context menu; message rows provide their own.
window.addEventListener('contextmenu', (event) => {
  event.preventDefault();
});

router.start();

const target = document.getElementById('app');
if (target) {
  mount(App, { target });
}
