<script>
  import { onMount } from 'svelte'
  import { api } from './api.js'

  let settings = null
  let jfURL = ''
  let jfUser = ''
  let jfPass = ''
  let koitoURL = ''
  let koitoKey = ''
  let lastfmUser = ''
  let lastfmKey = ''
  let msg = ''
  let err = ''

  onMount(refresh)

  async function refresh() {
    settings = await api('/api/settings')
  }

  async function saveJellyfin() {
    err = msg = ''
    try {
      const res = await api('/api/jellyfin/login', {
        method: 'POST',
        body: { url: jfURL, username: jfUser, password: jfPass },
      })
      msg = `Connected to Jellyfin as ${res.user}`
      jfPass = ''
      await refresh()
    } catch (e) {
      err = e.message
    }
  }

  async function saveStats() {
    err = msg = ''
    try {
      await api('/api/settings', {
        method: 'POST',
        body: {
          koito_url: koitoURL,
          koito_key: koitoKey,
          lastfm_user: lastfmUser,
          lastfm_key: lastfmKey,
        },
      })
      msg = 'Saved'
      koitoKey = lastfmKey = ''
      await refresh()
    } catch (e) {
      err = e.message
    }
  }

  $: jfConnected = settings?.jellyfin?.url
</script>

<div class="wrap stack">
  <h1>Settings</h1>

  <section class="card">
    <h2>Jellyfin</h2>
    {#if jfConnected}
      <p class="connected">Connected as {settings.jellyfin.user || 'user'} at {settings.jellyfin.url}</p>
      <p class="muted">Log in again to change server or account.</p>
    {:else}
      <p class="muted">Your library streams directly from Jellyfin.</p>
    {/if}
    <form on:submit|preventDefault={saveJellyfin}>
      <div class="grid">
        <div class="field">
          <label for="jfurl">Server URL</label>
          <input id="jfurl" bind:value={jfURL} placeholder="https://jellyfin.example.com" />
        </div>
        <div class="field">
          <label for="jfuser">Username</label>
          <input id="jfuser" bind:value={jfUser} autocomplete="username" />
        </div>
        <div class="field">
          <label for="jfpass">Password</label>
          <input id="jfpass" type="password" bind:value={jfPass} autocomplete="current-password" />
        </div>
      </div>
      <div class="row">
        <button class="btn primary" type="submit">Connect</button>
      </div>
    </form>
  </section>

  <section class="card">
    <h2>Stats sources</h2>
    {#if settings?.koito?.url && settings.koito.key_set}
      <p class="connected">Koito connected at {settings.koito.url}</p>
    {/if}
    {#if settings?.lastfm?.user && settings.lastfm.key_set}
      <p class="connected">Last.fm connected as {settings.lastfm.user}</p>
    {/if}
    <p class="muted">Koito is the default pool source; Last.fm is an alternative.</p>
    <form on:submit|preventDefault={saveStats}>
      <div class="grid">
        <div class="field">
          <label for="kurl">Koito URL</label>
          <input id="kurl" bind:value={koitoURL} placeholder="https://koito.example.com" />
        </div>
        <div class="field">
          <label for="kkey">Koito API key</label>
          <input id="kkey" type="password" bind:value={koitoKey} />
        </div>
        <div class="field">
          <label for="luser">Last.fm username</label>
          <input id="luser" bind:value={lastfmUser} />
        </div>
        <div class="field">
          <label for="lkey">Last.fm API key</label>
          <input id="lkey" type="password" bind:value={lastfmKey} />
        </div>
      </div>
      <div class="row">
        <button class="btn primary" type="submit">Save</button>
      </div>
    </form>
  </section>

  <p class="error">{err}</p>
  <p class="ok">{msg}</p>
</div>

<style>
  .connected {
    color: var(--accent);
    margin: 0;
  }
  .stack {
    display: flex;
    flex-direction: column;
    gap: 20px;
    padding-top: 32px;
    padding-bottom: 64px;
  }
  h1,
  h2,
  p {
    margin: 0 0 14px;
  }
  form {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .grid {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 14px;
  }
  .row {
    display: flex;
    gap: 10px;
  }
  .ok {
    color: #8fce74;
  }
  @media (max-width: 640px) {
    .grid {
      grid-template-columns: 1fr;
    }
  }
</style>
