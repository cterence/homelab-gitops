<script>
  import { createEventDispatcher, onMount } from 'svelte'
  import { api } from './api.js'

  const dispatch = createEventDispatcher()

  export let list

  let songs = []
  let ranking = []
  let search = ''
  let results = []
  let busy = false
  let err = ''
  let msg = ''

  // two-step inline confirmations instead of native dialogs
  let armed = null
  let armTimer = null

  function arm(which, fn) {
    clearTimeout(armTimer)
    if (armed !== which) {
      armed = which
      armTimer = setTimeout(() => (armed = null), 4000)

      return
    }

    armed = null
    fn()
  }

  async function reset() {
    try {
      await api(`/api/lists/${list.id}/reset`, { method: 'POST' })
      await refresh()
    } catch (e) {
      err = e.message
    }
  }

  onMount(refresh)

  async function refresh() {
    const [lists, s, r] = await Promise.all([
      api('/api/lists'),
      api(`/api/lists/${list.id}/songs`),
      api(`/api/lists/${list.id}/ranking`),
    ])
    const mine = lists.find((l) => l.id === list.id)
    if (mine) list = mine
    songs = s
    ranking = r
  }

  async function pull() {
    err = msg = ''
    busy = true
    try {
      const res = await api(`/api/lists/${list.id}/pool`, { method: 'POST' })
      msg = `Pooled ${res.added} songs (${res.skipped} unmatched in Jellyfin)`
      await refresh()
    } catch (e) {
      err = e.message
    }
    busy = false
  }

  async function runSearch() {
    err = ''
    if (search.trim().length < 2) {
      results = []
      return
    }
    try {
      results = await api(`/api/jellyfin/search?q=${encodeURIComponent(search)}`)
    } catch (e) {
      err = e.message
    }
  }

  async function add(jfID) {
    err = ''
    try {
      await api(`/api/lists/${list.id}/songs`, { method: 'POST', body: { jf_id: jfID } })
      await refresh()
    } catch (e) {
      err = e.message
    }
  }

  async function remove(id) {
    await api(`/api/lists/${list.id}/songs/${id}`, { method: 'DELETE' })
    await refresh()
  }

  async function finish() {
    await api(`/api/lists/${list.id}/finish`, { method: 'POST' })
    await refresh()
  }

  function rank() {
    dispatch('rank')
  }
</script>

<div class="wrap stack">
  <header>
    <button class="muted back" on:click={() => dispatch('back')}>&larr; Toplists</button>
    <h1>{list.name}</h1>
    <p class="muted">
      <span class="badge {list.status}">{list.status}</span>
      {list.source} · top {list.top_n} · {list.songs} songs · {list.matches} matches
      {#if list.status === 'active'}· top {list.top_n} stable for {list.stable_streak}/{list.stable_limit} matches{/if}
    </p>
  </header>

  <p class="error">{err}</p>
  <p class="ok">{msg}</p>

  {#if list.status !== 'done'}
    <section class="card">
      <div class="row between">
        <h2>Candidate pool</h2>
        <div class="row">
          <button class="btn" class:danger={armed === 'pull'} disabled={busy} on:click={() => arm('pull', pull)}>
            {busy ? 'Pulling…' : armed === 'pull' ? 'Replace pool?' : 'Pull top played'}
          </button>
          <button class="btn" class:danger={armed === 'reset'} on:click={() => arm('reset', reset)}>
            {armed === 'reset' ? 'Wipe matches?' : 'Reset ranking'}
          </button>
          <button class="btn" class:danger={armed === 'finish'} on:click={() => arm('finish', finish)}>
            {armed === 'finish' ? 'Lock it in?' : 'Finish now'}
          </button>
          {#if list.status === 'active'}
            <button class="btn primary" on:click={rank}>Rank</button>
          {:else if songs.length >= 2}
            <button class="btn primary" on:click={rank}>Start ranking</button>
          {/if}
        </div>
      </div>

      <div class="addsearch">
        <input placeholder="Add a song from Jellyfin…" bind:value={search} on:input={runSearch} />
        {#if results.length}
          <div class="results card">
            {#each results as r (r.jf_id)}
              <button class="result" on:click={() => add(r.jf_id)}>
                <span>{r.title}</span>
                <span class="muted">{r.artist} · {r.album}</span>
              </button>
            {/each}
          </div>
        {/if}
      </div>

      {#if songs.length}
        <ul class="pool">
          {#each songs as s (s.id)}
            <li>
              <img src={s.art} alt="" width="40" height="40" />
              <span class="titles">
                <span>{s.title}</span>
                <span class="muted">{s.artist}</span>
              </span>
              <span class="muted">{s.play_count} plays</span>
              <button class="btn danger" on:click={() => remove(s.id)} title="Remove">✕</button>
            </li>
          {/each}
        </ul>
      {:else}
        <p class="muted">Empty. Pull your most-played songs or add some manually.</p>
      {/if}
    </section>
  {/if}

  <section class="card">
    <div class="row between">
      <h2>Ranking</h2>
      <div class="row">
        <button class="btn" class:danger={armed === 'reset'} on:click={() => arm('reset', reset)}>
          {armed === 'reset' ? 'Wipe matches?' : 'Reset ranking'}
        </button>
        <a class="btn" href={`/api/lists/${list.id}/export.csv`}>Export CSV</a>
      </div>
    </div>
    {#if ranking.length}
      <ol class="ranklist">
        {#each ranking as s, i (s.id)}
          <li class:top={i < list.top_n}>
            <span class="num">{i + 1}</span>
            <img src={s.art} alt="" width="40" height="40" />
            <span class="titles">
              <span>{s.title}</span>
              <span class="muted">{s.artist}</span>
            </span>
            <span class="muted stats">{s.play_count} plays · {Math.round(s.rating)} elo · {s.matches} matches</span>
          </li>
        {/each}
      </ol>
    {:else}
      <p class="muted">Play some matches to build a ranking.</p>
    {/if}
  </section>
</div>

<style>
  .stack {
    display: flex;
    flex-direction: column;
    gap: 20px;
    padding-top: 24px;
    padding-bottom: 64px;
  }
  header h1 {
    margin: 8px 0;
  }
  .back {
    font-size: 14px;
  }
  .row {
    display: flex;
    gap: 10px;
    align-items: center;
  }
  .row.between {
    justify-content: space-between;
    flex-wrap: wrap;
  }
  h2,
  p {
    margin: 0;
  }
  .addsearch {
    position: relative;
    margin: 16px 0;
  }
  .addsearch input {
    width: 100%;
  }
  .results {
    position: absolute;
    z-index: 5;
    top: 46px;
    left: 0;
    right: 0;
    padding: 6px;
    max-height: 320px;
    overflow: auto;
  }
  .result {
    display: flex;
    justify-content: space-between;
    gap: 12px;
    width: 100%;
    padding: 8px 10px;
    border-radius: 8px;
    text-align: left;
  }
  .result:hover {
    background: var(--panel-2);
  }
  .pool,
  .ranklist {
    list-style: none;
    margin: 0;
    padding: 0;
  }
  .pool li,
  .ranklist li {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 6px 0;
  }
  .pool li + li,
  .ranklist li + li {
    border-top: 1px solid var(--line);
  }
  .titles {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-width: 0;
  }
  .titles span:first-child {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  img {
    border-radius: 6px;
  }
  .num {
    width: 2em;
    text-align: right;
    color: var(--muted);
    font-variant-numeric: tabular-nums;
  }
  .top .num {
    color: var(--accent);
    font-weight: 700;
  }
  .stats {
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }
  .ok {
    color: #8fce74;
  }
  a.btn {
    text-decoration: none;
    display: inline-block;
  }
</style>
