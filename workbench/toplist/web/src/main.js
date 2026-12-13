import { mount } from 'svelte'
import App from './App.svelte'
import '@fontsource/bricolage-grotesque/600.css'
import './app.css'

if ('serviceWorker' in navigator) {
  addEventListener('load', () => navigator.serviceWorker.register('/sw.js'))
}

mount(App, { target: document.getElementById('app') })
