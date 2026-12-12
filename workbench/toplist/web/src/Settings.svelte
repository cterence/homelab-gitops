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
  let jfMsg = ''
  let jfErr = ''
  let statsMsg = ''
  let statsErr = ''

  onMount(refresh)

  async function refresh() {
    try {
      settings = await api('/api/settings')
      // prefill from what is stored so re-login does not mean retyping
      jfURL = settings.jellyfin.url || jfURL
      jfUser = settings.jellyfin.user || jfUser
      koitoURL = settings.koito.url || koitoURL
      lastfmUser = settings.lastfm.user || lastfmUser
    } catch (e) {
      statsErr = e.message
    }
  }

  async function saveJellyfin() {
    jfErr = jfMsg = ''
    try {
      const res = await api('/api/jellyfin/login', {
        method: 'POST',
        body: { url: jfURL, username: jfUser, password: jfPass },
      })
      jfMsg = `Connected to Jellyfin as ${res.user}`
      jfPass = ''
      await refresh()
    } catch (e) {
      jfErr = e.message
    }
  }

  async function saveStats() {
    statsErr = statsMsg = ''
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
      statsMsg = 'Saved'
      koitoKey = lastfmKey = ''
      await refresh()
    } catch (e) {
      statsErr = e.message
    }
  }

  // the server owns the keys, so only a delete can clear them
  async function disconnect(group) {
    statsErr = statsMsg = jfErr = jfMsg = ''
    try {
      await api(`/api/settings/${group}`, { method: 'DELETE' })
      await refresh()
      if (group === 'jellyfin') jfMsg = 'Disconnected'
      else statsMsg = 'Disconnected'
    } catch (e) {
      if (group === 'jellyfin') jfErr = e.message
      else statsErr = e.message
    }
  }

  $: jfConnected = settings?.jellyfin?.url
  $: koitoConnected = settings?.koito?.url && settings.koito.key_set
  $: lastfmConnected = settings?.lastfm?.user && settings.lastfm.key_set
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
      <p class="error" role="alert">{jfErr}</p>
      <p class="ok" role="status">{jfMsg}</p>
      <div class="row">
        <button class="btn primary" type="submit">Connect</button>
        {#if jfConnected}
          <button class="btn danger" type="button" on:click={() => disconnect('jellyfin')}>
            Disconnect
          </button>
        {/if}
      </div>
    </form>
  </section>

  <section class="card">
    <h2>Stats sources</h2>
    {#if koitoConnected}
      <p class="connected">Koito connected at {settings.koito.url}</p>
    {/if}
    {#if lastfmConnected}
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
          <input id="kkey" type="password" bind:value={koitoKey} autocomplete="off" />
        </div>
        <div class="field">
          <label for="luser">Last.fm username</label>
          <input id="luser" bind:value={lastfmUser} />
        </div>
        <div class="field">
          <label for="lkey">Last.fm API key</label>
          <input id="lkey" type="password" bind:value={lastfmKey} autocomplete="off" />
        </div>
      </div>
      <p class="error" role="alert">{statsErr}</p>
      <p class="ok" role="status">{statsMsg}</p>
      <div class="row">
        <button class="btn primary" type="submit">Save</button>
        {#if koitoConnected}
          <button class="btn danger" type="button" on:click={() => disconnect('koito')}>
            Disconnect Koito
          </button>
        {/if}
        {#if lastfmConnected}
          <button class="btn danger" type="button" on:click={() => disconnect('lastfm')}>
            Disconnect Last.fm
          </button>
        {/if}
      </div>
    </form>
  </section>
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
    flex-wrap: wrap;
  }
  .row .btn {
    min-height: 44px;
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
