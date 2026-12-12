<script>
  import { createEventDispatcher, onMount } from 'svelte'
  import { api } from './api.js'

  const dispatch = createEventDispatcher()

  let lists = []
  let err = ''
  let showCreate = false
  let name = ''
  let source = 'koito'
  let topN = 20
  let poolSel = '100'
  let poolCustom = 50

  onMount(refresh)

  async function refresh() {
    lists = await api('/api/lists')
  }

  async function create() {
    err = ''
    const poolSize = poolSel === 'custom' ? +poolCustom : +poolSel
    try {
      const res = await api('/api/lists', {
        method: 'POST',
        body: { name, source, top_n: +topN, pool_size: poolSize },
      })
      name = ''
      showCreate = false
      await refresh()
      // land straight in the new list: its pool is the first thing to fill
      const created = lists.find((l) => l.id === res.id)
      if (created) dispatch('open', created)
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

<svelte:window on:keydown={(e) => e.key === 'Escape' && (showCreate = false)} />

<div class="wrap stack">
  <div class="heading">
    <h1>Toplists</h1>
    <button class="btn primary" on:click={() => (showCreate = true)}>+ New list</button>
  </div>

  {#if showCreate}
    <div
      class="overlay"
      role="dialog"
      aria-modal="true"
      aria-label="Create list"
      on:click|self={() => (showCreate = false)}
    >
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
            <select id="pool" bind:value={poolSel}>
              <option value="32">32 songs</option>
              <option value="64">64 songs</option>
              <option value="100">100 songs</option>
              <option value="128">128 songs</option>
              <option value="256">256 songs</option>
              <option value="custom">Custom…</option>
            </select>
            {#if poolSel === 'custom'}
              <input
                id="poolcustom"
                type="number"
                min="2"
                max="500"
                bind:value={poolCustom}
                placeholder="2–500"
                required
              />
            {/if}
          </div>
        </div>
        <p class="error">{err}</p>
        <div class="row">
          <button class="btn primary" type="submit">Create list</button>
          <button class="btn" type="button" on:click={() => (showCreate = false)}>Cancel</button>
        </div>
      </form>
    </div>
  {/if}

  <div class="lists">
    {#each lists as l (l.id)}
      <div
        class="card list"
        role="button"
        tabindex="0"
        on:click={() => dispatch('open', l)}
        on:keydown={(e) => (e.key === 'Enter' || e.key === ' ') && dispatch('open', l)}
      >
        <div class="head">
          <strong>{l.name}</strong>
          <span class="badge {l.status}">{l.status === 'pooling' ? 'pool' : l.status === 'active' ? 'ranking' : 'done'}</span>
          <button class="btn danger del" title="Delete list" on:click|stopPropagation={() => remove(l)}>
            {confirmingId === l.id ? 'Delete?' : '✕'}
          </button>
        </div>
        <span class="muted">
          {l.source} · top {l.top_n} · {l.songs} songs · {l.matches} matches
          {#if l.status === 'active'}· stable {l.stable_streak}/{l.stable_limit}{/if}
        </span>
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
  .heading {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.55);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 20;
    padding: 16px;
  }
  .overlay form {
    width: min(680px, 100%);
  }
  .overlay .row {
    gap: 10px;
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
  .list {
    display: flex;
    flex-direction: column;
    gap: 8px;
    text-align: left;
    cursor: pointer;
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
  }
  .head strong {
    min-width: 0;
    flex: 1;
  }
  .head .badge {
    flex-shrink: 0;
    white-space: nowrap;
  }
  .del {
    padding: 4px 10px;
    font-size: 13px;
    opacity: 0.6;
    /* no lift, no reveal: the button keeps its place */
    transform: none;
  }
  .del:hover,
  .del:focus-visible {
    transform: none;
    opacity: 1;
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
