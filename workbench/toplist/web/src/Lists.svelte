<script>
  import { createEventDispatcher, onMount } from 'svelte'
  import { api } from './api.js'

  const dispatch = createEventDispatcher()

  let lists = []
  let err = ''
  let name = ''
  let source = 'koito'
  let topN = 20
  let poolSize = 100

  onMount(refresh)

  async function refresh() {
    lists = await api('/api/lists')
  }

  async function create() {
    err = ''
    try {
      await api('/api/lists', {
        method: 'POST',
        body: { name, source, top_n: +topN, pool_size: +poolSize },
      })
      name = ''
      await refresh()
    } catch (e) {
      err = e.message
    }
  }

  // two-step inline confirmation instead of a native dialog
  let confirmingId = null
  let confirmTimer = null

  async function remove(l) {
    if (confirmingId !== l.id) {
      confirmingId = l.id
      clearTimeout(confirmTimer)
      confirmTimer = setTimeout(() => (confirmingId = null), 4000)

      return
    }

    clearTimeout(confirmTimer)
    confirmingId = null

    try {
      await api(`/api/lists/${l.id}`, { method: 'DELETE' })
      await refresh()
    } catch (e) {
      err = e.message
    }
  }
</script>

<div class="wrap stack">
  <h1>Toplists</h1>

  <form class="card" on:submit|preventDefault={create}>
    <div class="grid">
      <div class="field">
        <label for="name">Name</label>
        <input id="name" bind:value={name} placeholder="All-time favorites" required />
      </div>
      <div class="field">
        <label for="source">Stats source</label>
        <select id="source" bind:value={source}>
          <option value="koito">Koito</option>
          <option value="lastfm">Last.fm</option>
          <option value="jellyfin">Jellyfin plays</option>
        </select>
      </div>
      <div class="field">
        <label for="topn">List size (top N)</label>
        <input id="topn" type="number" min="1" max="200" bind:value={topN} />
      </div>
      <div class="field">
        <label for="pool">Candidate pool</label>
        <select id="pool" bind:value={poolSize}>
          <option value="32">32 songs</option>
          <option value="64">64 songs</option>
          <option value="100">100 songs</option>
          <option value="128">128 songs</option>
          <option value="256">256 songs</option>
        </select>
      </div>
    </div>
    <div class="row">
      <button class="btn primary" type="submit">Create list</button>
    </div>
  </form>

  <p class="error">{err}</p>

  <div class="lists">
    {#each lists as l (l.id)}
      <div class="rowcard">
        <button class="card list" on:click={() => dispatch('open', l)}>
          <div class="head">
            <strong>{l.name}</strong>
            <span class="badge {l.status}">{l.status === 'pooling' ? 'pool' : l.status === 'active' ? 'ranking' : 'done'}</span>
          </div>
          <span class="muted">
            {l.source} · top {l.top_n} · {l.songs} songs · {l.matches} matches
            {#if l.status === 'active'}· stable {l.stable_streak}/{l.stable_limit}{/if}
          </span>
        </button>
        <button class="btn danger del" title="Delete list" on:click={() => remove(l)}>
          {confirmingId === l.id ? 'Delete?' : '✕'}
        </button>
      </div>
    {:else}
      <p class="muted">No lists yet. Create one, pull your most-played songs, and start ranking.</p>
    {/each}
  </div>
</div>

<style>
  .stack {
    display: flex;
    flex-direction: column;
    gap: 20px;
    padding-top: 32px;
    padding-bottom: 64px;
  }
  h1,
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
    grid-template-columns: 1fr 1fr 1fr 1fr;
    gap: 14px;
  }
  .row {
    display: flex;
  }
  .lists {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 14px;
  }
  .rowcard {
    position: relative;
  }
  .del {
    position: absolute;
    top: 10px;
    right: 10px;
    padding: 4px 10px;
    font-size: 13px;
    opacity: 0.6;
    /* the button must not move: no lift on hover, no layout shift */
    transform: none;
  }
  .del:hover {
    transform: none;
    opacity: 1;
  }
  .rowcard:hover .del,
  .del:focus-visible {
    opacity: 1;
  }
  .list {
    display: flex;
    flex-direction: column;
    gap: 8px;
    text-align: left;
    transition:
      transform 0.15s ease,
      border-color 0.15s ease;
  }
  .list:hover {
    transform: translateY(-2px);
    border-color: var(--accent);
  }
  .head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
    /* the corner belongs to the delete button */
    padding-right: 34px;
  }
  .head strong {
    min-width: 0;
  }
  .head .badge {
    flex-shrink: 0;
    white-space: nowrap;
  }
  @media (max-width: 720px) {
    .grid {
      grid-template-columns: 1fr 1fr;
    }
    .lists {
      grid-template-columns: 1fr;
    }
  }
</style>
