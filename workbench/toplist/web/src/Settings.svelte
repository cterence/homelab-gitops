<script>
  import { onDestroy, onMount } from 'svelte'
  import { ArrowRight } from '@lucide/svelte'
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
  // hand matches the pull replays before it searches, kept per chart entry
  let pins = []
  let pinsErr = ''
  // quick connect: the server hands out a code, Jellyfin approves it, the
  // browser polls until it does, so no password is typed into this app
  let qc = null
  let qcBusy = false
  let qcTimer = null

  onMount(refresh)
  onDestroy(() => clearTimeout(qcTimer))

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

    await loadPins()
  }

  async function loadPins() {
    try {
      pins = await api('/api/mappings')
    } catch (e) {
      pinsErr = e.message
    }
  }

  async function dropPin(p) {
    pinsErr = ''
    try {
      await api(`/api/mappings?title=${encodeURIComponent(p.title)}&artist=${encodeURIComponent(p.artist)}`, {
        method: 'DELETE',
      })
      await loadPins()
    } catch (e) {
      pinsErr = e.message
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

  async function startQuickConnect() {
    jfErr = jfMsg = ''
    qcBusy = true
    try {
      const res = await api('/api/jellyfin/quickconnect', { method: 'POST', body: { url: jfURL } })
      qc = { code: res.code, secret: res.secret, url: jfURL }
      pollQuickConnect()
    } catch (e) {
      jfErr = e.message
    }
    qcBusy = false
  }

  async function pollQuickConnect() {
    try {
      const res = await api('/api/jellyfin/quickconnect/connect', {
        method: 'POST',
        body: { url: qc.url, secret: qc.secret },
      })
      if (res.user) {
        qc = null
        jfMsg = `Connected to Jellyfin as ${res.user}`
        await refresh()
        return
      }
    } catch (e) {
      jfErr = e.message
      qc = null
      return
    }
    qcTimer = setTimeout(pollQuickConnect, 2000)
  }

  function cancelQuickConnect() {
    clearTimeout(qcTimer)
    qc = null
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
    <div class="field">
      <label for="jfurl">Server URL</label>
      <input
        id="jfurl"
        bind:value={jfURL}
        placeholder="https://jellyfin.example.com"
        disabled={settings?.jellyfin?.locked}
      />
      {#if settings?.jellyfin?.locked}
        <p class="muted">Set by the deployment; the browser cannot change it.</p>
      {/if}
    </div>

    {#if qc}
      <div class="qc">
        <p>Open Jellyfin, then enter this code under your user menu → Quick Connect:</p>
        <p class="code">{qc.code}</p>
        <p class="muted" role="status">Waiting for approval…</p>
        <button class="btn" type="button" on:click={cancelQuickConnect}>Cancel</button>
      </div>
    {:else}
      <div class="row">
        <button class="btn primary" type="button" disabled={qcBusy} on:click={startQuickConnect}>
          {qcBusy ? 'Starting…' : 'Quick Connect'}
        </button>
        {#if jfConnected}
          <button class="btn danger" type="button" on:click={() => disconnect('jellyfin')}>
            Disconnect
          </button>
        {/if}
      </div>
    {/if}

    {#if jfErr}<p class="error" role="alert">{jfErr}</p>{/if}
    {#if jfMsg}<p class="ok" role="status">{jfMsg}</p>{/if}

    <details class="fallback">
      <summary>Sign in with a password instead</summary>
      <form on:submit|preventDefault={saveJellyfin}>
        <div class="grid">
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
          <button class="btn" type="submit">Connect</button>
        </div>
      </form>
    </details>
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
          <input
            id="kurl"
            bind:value={koitoURL}
            placeholder="https://koito.example.com"
            disabled={settings?.koito?.locked}
          />
          {#if settings?.koito?.locked}
            <p class="muted">Set by the deployment; the browser cannot change it.</p>
          {/if}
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
      {#if statsErr}<p class="error" role="alert">{statsErr}</p>{/if}
      {#if statsMsg}<p class="ok" role="status">{statsMsg}</p>{/if}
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

  <section class="card">
    <h2>Hand matches</h2>
    <p class="muted">
      Chart entries matched by hand. Every pull resolves them before searching,
      so a wrong one silently overrides the match.
    </p>
    {#if pinsErr}<p class="error" role="alert">{pinsErr}</p>{/if}
    {#each pins as p (p.title + '\u0000' + p.artist)}
      <div class="pinrow">
        <div class="pin">
          <span class="pinlabel">Chart</span>
          <span class="titles">
            <span>{p.title || 'Untitled'}</span>
            <span class="muted">{p.artist}</span>
          </span>
        </div>
        <span class="arrow" aria-hidden="true"><ArrowRight size={16} /></span>
        <div class="pin">
          <span class="pinlabel">In Jellyfin</span>
          {#if p.matched_title}
            <span class="titles">
              <span>{p.matched_title}</span>
              <span class="muted">{p.matched_artist}{#if p.matched_album} · {p.matched_album}{/if}</span>
            </span>
          {:else}
            <span class="muted unavailable">Item unavailable</span>
          {/if}
        </div>
        <button
          class="btn danger"
          on:click={() => dropPin(p)}
          aria-label={`Forget the match for ${p.title}`}
        >
          Forget
        </button>
      </div>
    {:else}
      <p class="muted">No hand matches recorded.</p>
    {/each}
  </section>
</div>

<style>
  .connected {
    color: #8fce74;
  }
  .stack {
    display: flex;
    flex-direction: column;
    gap: 20px;
    padding-top: 32px;
    padding-bottom: 64px;
  }
  /* one rhythm for every card child, so new controls inherit their spacing */
  .card {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  h1,
  h2,
  p {
    margin: 0;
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
  .pinrow {
    display: flex;
    align-items: center;
    gap: 14px;
    flex-wrap: wrap;
    padding: 10px 0;
    border-top: 1px solid var(--line);
  }
  .pin {
    flex: 1;
    min-width: 180px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .pinlabel {
    font-size: 12px;
    color: var(--muted);
  }
  .pinrow .titles {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }
  .pinrow .titles span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .pinrow .unavailable {
    font-size: 14px;
  }
  .arrow {
    color: var(--muted);
    flex-shrink: 0;
  }
  .pinrow .btn {
    flex-shrink: 0;
    margin-left: auto;
  }
  .qc {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 12px;
    border: 1px solid var(--line);
    border-radius: var(--radius);
    padding: 16px;
  }
  .code {
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 32px;
    letter-spacing: 6px;
    color: var(--ink);
  }
  .fallback summary {
    display: flex;
    align-items: center;
    min-height: 44px;
    color: var(--muted);
    cursor: pointer;
  }
  .fallback form {
    margin-top: 14px;
  }
  @media (max-width: 640px) {
    .grid {
      grid-template-columns: 1fr;
    }
  }
</style>
