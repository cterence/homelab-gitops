<script>
  import { createEventDispatcher, onDestroy, onMount, tick } from 'svelte'
  import { ArrowRight, ChevronDown, Pause, Play, Search, SkipBack, SkipForward, X } from '@lucide/svelte'
  import { api } from './api.js'
  import { meta, statusLabel, trackLabel } from './labels.js'
  import { needsSeek } from './playback.js'

  const dispatch = createEventDispatcher()

  export let list

  let songs = []
  let search = ''
  let results = []
  let busy = false
  let adding = false
  let err = ''
  let msg = ''
  let unmatched = []
  // the report holds two kinds of row: a miss has no item, a duplicate mapped
  // to one the pool already holds — they answer different questions
  $: missed = unmatched.filter((u) => u.reason !== 'duplicate')
  $: duped = unmatched.filter((u) => u.reason === 'duplicate')
  let poolOpen = false
  // a pull reads exactly pool_size chart entries, so a dirty chart leaves the
  // pool short: filling is the remedy, offered only when it came up short
  $: short = list.status === 'pooling' && songs.length > 0 && songs.length < list.pool_size
  // a precondition failure is almost always missing Settings, so link there
  let errHref = ''
  // pull errors render inline in the empty state, next to the button
  let pullErr = ''
  let pullErrHref = ''

  function fail(e) {
    err = e.message
    errHref = e.status === 412 ? '#/settings' : ''
  }

  function failPull(e) {
    pullErr = e.message
    pullErrHref = e.status === 412 ? '#/settings' : ''
  }

  // dialogs claim to be modal, so Tab stays inside them and focus returns to
  // whatever opened them
  let lastFocus = null

  function trapTab(e, root) {
    if (e.key !== 'Tab' || !root) return
    const items = root.querySelectorAll(
      'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href]',
    )
    if (!items.length) return
    const first = items[0]
    const last = items[items.length - 1]
    if (e.shiftKey && document.activeElement === first) {
      e.preventDefault()
      last.focus()
    } else if (!e.shiftKey && document.activeElement === last) {
      e.preventDefault()
      first.focus()
    }
  }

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
      fail(e)
    }
  }

  onMount(() => {
    addEventListener('keydown', onKey)
    refresh()
  })

  onDestroy(() => {
    removeEventListener('keydown', onKey)
    cancelAnimationFrame(waveRaf)
    cancelAnimationFrame(fadeRaf)
    audioCtx?.close().catch(() => {})
  })

  // the server sends one row per song; order and numbering are the client's
  // job, so the screen costs one pool read instead of two
  $: ranked = [...songs].sort(
    (a, b) => b.rating - a.rating || b.matches - a.matches || a.id - b.id,
  )
  // a ranking only exists once matches have been played: before that the rows
  // are the pool in pull order, and numbering them would claim an order the
  // app never computed. a done list always shows its final ranking.
  $: rankedYet = list.matches > 0 || list.status === 'done'

  async function refresh() {
    try {
      const [lists, s, u] = await Promise.all([
        api('/api/lists'),
        api(`/api/lists/${list.id}/songs`),
        api(`/api/lists/${list.id}/unmatched`),
      ])
      const mine = lists.find((l) => l.id === list.id)
      if (mine) list = mine
      songs = s
      unmatched = u
    } catch (e) {
      fail(e)
    }
  }

  async function pull() {
    err = msg = ''
    errHref = ''
    pullErr = ''
    pullErrHref = ''
    busy = true
    try {
      const res = await api(`/api/lists/${list.id}/pool`, { method: 'POST' })
      msg = pooled(res)
      await refresh()
      // pool is filled: collapse it so Start ranking is the obvious next step
      poolOpen = false
    } catch (e) {
      // when the pool is empty the pull button lives in the empty state,
      // so its error renders there too
      if (songs.length === 0) failPull(e)
      else fail(e)
    }
    busy = false
  }

  // reads past pool_size so a chart full of missing tracks still fills the pool
  async function fill() {
    err = msg = ''
    errHref = ''
    busy = true
    try {
      const res = await api(`/api/lists/${list.id}/pool`, { method: 'POST', body: { fill: true } })
      msg = pooled(res)
      await refresh()
    } catch (e) {
      fail(e)
    }
    busy = false
  }

  // a pull that matched everything has nothing to report about misses
  function pooled(res) {
    const notes = []
    if (res.skipped) notes.push(`${res.skipped} found no song`)
    if (res.duplicate) notes.push(`${res.duplicate} matched a pooled song`)

    return notes.length
      ? `Pooled ${res.added} songs (${notes.join(', ')})`
      : `Pooled ${res.added} songs`
  }

  async function dismissUnmatched(u) {
    try {
      await api(`/api/lists/${list.id}/unmatched/${u.id}`, { method: 'DELETE' })
      await refresh()
    } catch (e) {
      fail(e)
    }
  }

  // hand-matching: a dialog with its own search, so the query can be fixed.
  // it serves an unmatched chart entry and a pooled song that points at the
  // wrong Jellyfin item (renamed, rescanned, or only just added).
  let findTarget = null // { unmatched } | { song }
  let findQuery = ''
  let findResults = []
  let findBusy = false
  let findErr = ''
  let findSeq = 0
  let findTimer = null
  let findInput = null
  let findBox = null

  async function openFind(target) {
    lastFocus = document.activeElement
    findTarget = target
    findQuery = [target.title, target.artist].filter(Boolean).join(' ')
    findResults = []
    findErr = ''
    await tick()
    findInput?.focus()
    findInput?.select()
    runFind()
  }

  function openFindUnmatched(u) {
    openFind({ unmatched: u, ...u })
  }

  function openFindSong(s) {
    openFind({ song: s, ...s })
  }

  function closeFind() {
    clearTimeout(findTimer)
    findSeq++
    findTarget = null
    findQuery = ''
    findResults = []
    findErr = ''
    findBusy = false
    lastFocus?.focus()
    lastFocus = null
  }

  function queueFind() {
    clearTimeout(findTimer)
    findTimer = setTimeout(runFind, 300)
  }

  async function runFind() {
    const q = findQuery.trim()
    if (q.length < 2) {
      findResults = []

      return
    }
    const seq = ++findSeq
    findBusy = true
    try {
      const found = await api(`/api/jellyfin/search?q=${encodeURIComponent(q)}`)
      if (seq === findSeq) {
        findResults = found
        findErr = ''
      }
    } catch (e) {
      if (seq === findSeq) findErr = e.message
    }
    if (seq === findSeq) findBusy = false
  }

  async function pickFind(jfID) {
    const t = findTarget
    if (!t) return
    try {
      if (t.song) {
        // keep the rating: only the media pointer moves
        await api(`/api/lists/${list.id}/songs/${t.song.id}`, { method: 'PUT', body: { jf_id: jfID } })
        await refresh()
      } else {
        // the chart entry travels with the pick, so the next pull resolves it
        const u = t.unmatched
        await api(`/api/lists/${list.id}/songs`, {
          method: 'POST',
          body: { jf_id: jfID, title: u.title, artist: u.artist },
        })
        await dismissUnmatched(u)
      }
      closeFind()
    } catch (e) {
      findErr = e.message
    }
  }

  // ranking preview player, styled like a match side
  let previewSong = null
  let previewIdx = null
  let pausedNow = true
  let playerEl = null
  let playerPath = null
  let previewBox = null
  let audioCtx = null
  let analyser = null
  let waveRaf = 0
  const waveBuf = new Uint8Array(1024)
  const reducedMotion = matchMedia('(prefers-reduced-motion: reduce)').matches
  const FADE_MS = 280
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
  let fadeRaf = 0

  // a preview starts and stops like a match side: the volume ramps, never cuts
  function fade(el, to) {
    cancelAnimationFrame(fadeRaf)
    if (reducedMotion) {
      el.volume = to
      return
    }
    const from = el.volume
    const start = performance.now()
    const ramp = () => {
      const t = Math.min(1, (performance.now() - start) / FADE_MS)
      el.volume = from + (to - from) * t
      if (t < 1) fadeRaf = requestAnimationFrame(ramp)
    }
    fadeRaf = requestAnimationFrame(ramp)
  }

  function startPlayer() {
    if (!playerEl) return
    playerEl.volume = 0
    playerEl
      .play()
      .then(() => fade(playerEl, 1))
      .catch((why) => console.warn('play blocked:', why.name))
  }

  function openPreview(i) {
    lastFocus = document.activeElement
    playIdx(i)
    // a scrolling waveform is motion; reduced-motion keeps the flat line
    if (!reducedMotion) waveRaf = requestAnimationFrame(drawWave)
  }

  async function playIdx(i) {
    const s = ranked[i]
    previewIdx = i
    const dur = s.duration_ms / 1000
    s.cue = dur > 30 ? dur * (0.25 + Math.random() * 0.5) : 0
    s.didSeek = false
    previewSong = s
    await tick()
    // keep the ranking row in view as the preview moves through it
    document.querySelectorAll('.ranklist li')[i]?.scrollIntoView({ block: 'nearest' })
    previewBox?.focus()
    ensureGraph()
    startPlayer()
  }

  function step(delta) {
    if (!ranked.length) return
    const i = previewIdx === null ? 0 : Math.max(0, Math.min(previewIdx + delta, ranked.length - 1))
    playIdx(i)
  }

  async function togglePause() {
    const el = playerEl
    if (!el) return
    if (el.paused) {
      startPlayer()

      return
    }
    fade(el, 0)
    await sleep(FADE_MS + 40)
    if (el === playerEl) el.pause()
  }

  async function closePreview() {
    cancelAnimationFrame(waveRaf)
    cancelAnimationFrame(fadeRaf)
    lastFocus?.focus()
    lastFocus = null
    const el = playerEl
    previewIdx = null
    if (el && !el.paused) {
      fade(el, 0)
      // the element stays mounted during the ramp, so it must be paused after
      await sleep(FADE_MS + 40)
      el.pause()
    }
    previewSong = null
  }

  function ensureGraph() {
    if (!audioCtx) audioCtx = new AudioContext()
    if (!analyser) {
      const src = audioCtx.createMediaElementSource(playerEl)
      analyser = audioCtx.createAnalyser()
      analyser.fftSize = waveBuf.length
      src.connect(analyser).connect(audioCtx.destination)
    }
    if (audioCtx.state === 'suspended') audioCtx.resume().catch(() => {})
  }

  // Jellyfin direct play ignores the start offset: seek to the cue client side
  function seekPlayer(e) {
    const el = e.target
    const s = previewSong
    if (!s) return
    if (!needsSeek({ duration: el.duration, fullSeconds: s.duration_ms / 1000, startSec: s.cue, didSeek: s.didSeek }))
      return
    el.currentTime = s.cue
    s.didSeek = true
  }

  function drawWave() {
    waveRaf = requestAnimationFrame(drawWave)
    if (!playerPath) return
    if (analyser && previewSong && !pausedNow) {
      analyser.getByteTimeDomainData(waveBuf)
      const N = 64
      let d = ''
      for (let i = 0; i < N; i++) {
        const v = waveBuf[Math.floor((i * waveBuf.length) / N)] / 128 - 1
        d += (i === 0 ? 'M' : 'L') + ((i * 120) / (N - 1)).toFixed(1) + ',' + Math.max(1, Math.min(19, 10 - v * 16)).toFixed(1)
      }
      playerPath.setAttribute('d', d)
    } else {
      playerPath.setAttribute('d', 'M0,10 L120,10')
    }
  }

  function onKey(e) {
    if (e.target.tagName === 'INPUT' || !previewSong) return
    switch (e.key) {
      case 'ArrowDown': case 'ArrowRight':
        e.preventDefault()
        step(1)
        break
      case 'ArrowUp': case 'ArrowLeft':
        e.preventDefault()
        step(-1)
        break
      case ' ':
        e.preventDefault()
        togglePause()
        break
      case 'Escape':
        closePreview()
        break
    }
  }

  // one search per pause in typing; the sequence drops out-of-order answers
  let searchTimer = null
  let searchSeq = 0

  function queueSearch() {
    clearTimeout(searchTimer)
    searchTimer = setTimeout(runSearch, 300)
  }

  async function runSearch() {
    err = ''
    errHref = ''
    const seq = ++searchSeq
    if (search.trim().length < 2) {
      results = []
      return
    }
    try {
      const found = await api(`/api/jellyfin/search?q=${encodeURIComponent(search)}`)
      if (seq === searchSeq) results = found
    } catch (e) {
      if (seq === searchSeq) fail(e)
    }
  }

  async function add(jfID) {
    // a second tap while the first is in flight would pool the same item twice
    if (adding) return
    adding = true
    err = ''
    errHref = ''
    try {
      await api(`/api/lists/${list.id}/songs`, { method: 'POST', body: { jf_id: jfID } })
      await refresh()
    } catch (e) {
      fail(e)
    } finally {
      adding = false
    }
  }

  async function remove(id) {
    try {
      await api(`/api/lists/${list.id}/songs/${id}`, { method: 'DELETE' })
      await refresh()
    } catch (e) {
      fail(e)
    }
  }

  async function finish() {
    try {
      await api(`/api/lists/${list.id}/finish`, { method: 'POST' })
      await refresh()
    } catch (e) {
      fail(e)
    }
  }

  function rank() {
    dispatch('rank')
  }
</script>

<div class="wrap stack">
  <header>
    <button class="muted back" on:click={() => dispatch('back')}>&larr; Toplists</button>
    <h1>{list.name}</h1>
    <p class="muted facts">
      <span class="badge {list.status}">{statusLabel(list.status)}</span>
      <span>{list.source}</span>
      <span><b>{songs.length}</b> songs</span>
      <span><b>{list.matches}</b> matches</span>
    </p>
  </header>

  {#if err}
    <p class="error" role="alert">
      {err}
      {#if errHref}<a href={errHref}>Open Settings</a>{/if}
    </p>
  {/if}
  {#if msg}<p class="ok">{msg}</p>{/if}

  <section class="card">
    <div class="row between">
      <h2>Ranking</h2>
      <div class="actions">
        {#if list.status === 'active'}
          <button class="btn primary" on:click={rank}>Continue ranking</button>
        {:else if list.status !== 'done' && songs.length >= 2}
          <button class="btn primary" on:click={rank}>Start ranking</button>
        {/if}
        {#if songs.length > 0}
          <a class="btn" href={`/api/lists/${list.id}/export.csv`}>Export CSV</a>
        {/if}
      </div>
    </div>

    {#if list.status === 'active'}
      <p class="muted goal">
        Top {list.top_n} unchanged for {list.stable_limit} matches finishes the list
        <span class="count">{list.stable_streak}/{list.stable_limit}</span>
      </p>
    {/if}

    {#if !rankedYet && ranked.length}
      <p class="muted">No matches played yet.</p>
    {/if}

    {#if rankedYet && ranked.length}
      <ol class="ranklist">
        {#each ranked as s, i (s.id)}
          <li class:playing={previewIdx === i}>
            <button class="rowbtn" on:click={() => openPreview(i)} aria-label={`Preview ${s.title}`}>
              {#if previewIdx === i}
                <span class="num" aria-hidden="true">▶</span>
              {:else}
                <span class="num">{i + 1}</span>
              {/if}
              <img src={`${s.art}?w=80`} alt="" width="40" height="40" loading="lazy" decoding="async" />
              <span class="titles">
                <span>{s.title}</span>
                <span class="muted">{s.artist}</span>
              </span>
              <span class="muted stats">
                <span>{s.play_count} plays</span>
                <span>{Math.round(s.rating)} elo</span>
                <span>{s.wins}W-{s.losses}L</span>
              </span>
            </button>
          </li>
        {/each}
      </ol>
    {:else if list.status === 'pooling' && songs.length === 0}
      <div class="emptystate">
        <button class="btn primary" disabled={busy} on:click={pull}>
          {busy ? 'Pulling…' : 'Pull top played'}
        </button>
        {#if pullErr}
          <p class="error" role="alert">
            {pullErr}
            {#if pullErrHref}<a href={pullErrHref}>Open Settings</a>{/if}
          </p>
        {/if}
      </div>
    {:else if list.status === 'pooling'}
      <p class="muted">Pool needs at least 2 songs.</p>
    {/if}

    {#if list.matches > 0}
      <div class="situational">
        {#if list.status === 'active'}
          <button class="btn" class:danger={armed === 'finish'} on:click={() => arm('finish', finish)}>
            {armed === 'finish' ? 'Lock it in?' : 'Finish now'}
          </button>
        {/if}
        <button class="btn" class:danger={armed === 'reset'} on:click={() => arm('reset', reset)}>
          {armed === 'reset' ? 'Wipe matches?' : 'Reset ranking'}
        </button>
      </div>
    {/if}
  </section>

  {#if list.status !== 'done'}
    <details class="card" bind:open={poolOpen}>
      <summary>
        Candidate pool
        <span class="muted facts">
          <span>{songs.length} songs</span>
          {#if missed.length}<span>{missed.length} found no song</span>{/if}
          {#if duped.length}<span>{duped.length} matched a pooled song</span>{/if}
          {#if list.status === 'active'}<span>frozen</span>{/if}
          <span class="chev" aria-hidden="true"><ChevronDown size={16} /></span>
        </span>
      </summary>

      {#if list.status === 'pooling' && missed.length}
        <details class="umblock">
          <summary>
            Jellyfin found no song
            <span class="muted">{missed.length === 1 ? '1 chart entry' : `${missed.length} chart entries`}</span>
            <span class="chev" aria-hidden="true"><ChevronDown size={16} /></span>
          </summary>
          <p class="muted">No Jellyfin match found.</p>
          {#each missed as u (u.id)}
            <div class="umrow">
              <div class="pin">
                <span class="pinlabel">Chart</span>
                <span class="titles">
                  <span>{u.title || 'Untitled'}</span>
                  <span class="muted">{meta(u.artist, u.album)}</span>
                </span>
              </div>
              <span class="row actions">
                <button class="btn" on:click={() => openFindUnmatched(u)}>Find</button>
                <button class="btn danger" on:click={() => dismissUnmatched(u)} title="Leave this entry out of the pool">Skip</button>
              </span>
            </div>
          {/each}
        </details>
      {/if}

      {#if list.status === 'pooling' && duped.length}
        <details class="umblock">
          <summary>
            Matched a song already in the pool
            <span class="muted">{duped.length === 1 ? '1 chart entry' : `${duped.length} chart entries`}</span>
            <span class="chev" aria-hidden="true"><ChevronDown size={16} /></span>
          </summary>
          <p class="muted">Already in the pool.</p>
          {#each duped as u (u.id)}
            <div class="umrow">
              <div class="pin">
                <span class="pinlabel">Chart</span>
                <span class="titles">
                  <span>{u.title || 'Untitled'}</span>
                  <span class="muted">{meta(u.artist, u.album)}</span>
                </span>
              </div>
              <span class="arrow" aria-hidden="true"><ArrowRight size={16} /></span>
              <div class="pin">
                <span class="pinlabel">In Jellyfin</span>
                {#if u.matched_title}
                  <span class="titles">
                    <span>{u.matched_title}</span>
                    <span class="muted">{meta(u.matched_artist, u.matched_album)}</span>
                  </span>
                {:else}
                  <span class="muted">Item unavailable</span>
                {/if}
              </div>
              <span class="row actions">
                <button class="btn" on:click={() => openFindUnmatched(u)}>Pick another</button>
                <button class="btn" on:click={() => dismissUnmatched(u)} title="The match is right; clear the row">Confirm</button>
              </span>
            </div>
          {/each}
        </details>
      {/if}

      {#if list.status === 'pooling'}
        {#if songs.length > 0}
          <div class="row">
            <button
              class="btn"
              class:danger={armed === 'pull'}
              disabled={busy}
              on:click={() => arm('pull', pull)}
            >
              {busy ? 'Pulling…' : armed === 'pull' ? 'Replace pool?' : 'Pull top played'}
            </button>
          </div>
        {/if}

        {#if short}
          <div class="short">
            <p class="muted">Jellyfin matched {songs.length} of {list.pool_size} chart tracks.</p>
            <button class="btn" disabled={busy} on:click={fill}>
              {busy ? 'Filling…' : 'Fill from further down the chart'}
            </button>
          </div>
        {/if}

        <div class="addsearch">
          <input placeholder="Add a song from Jellyfin…" bind:value={search} on:input={queueSearch} />
          {#if results.length}
            <div class="results card">
              {#each results as r (r.jf_id)}
                <button class="result" disabled={adding} on:click={() => add(r.jf_id)}>
                  <span>{r.title}</span>
                  <span class="muted">{meta(r.artist, r.album)}</span>
                </button>
              {/each}
            </div>
          {/if}
        </div>
      {:else}
        <p class="muted">Pool is frozen during ranking.</p>
      {/if}

      {#if songs.length}
        <ul class="pool">
          {#each songs as s (s.id)}
            <li>
              <img src={`${s.art}?w=80`} alt="" width="40" height="40" loading="lazy" decoding="async" />
              <span class="titles">
                <span>{s.title}</span>
                <span class="muted">{s.artist}</span>
              </span>
              <span class="muted plays">{s.play_count} plays</span>
              <button
                class="btn iconbtn"
                on:click={() => openFindSong(s)}
                aria-label={`Match ${s.title} in Jellyfin`}
                title="Match in Jellyfin"
              >
                <Search size={16} />
              </button>
              {#if list.status === 'pooling'}
                <button class="btn iconbtn danger" on:click={() => remove(s.id)} aria-label={`Remove ${s.title}`}>
                  <X size={16} />
                </button>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
    </details>
  {/if}

  {#if previewSong}
    <div
      class="pov"
      role="dialog"
      aria-modal="true"
      aria-label="Preview song"
      tabindex="-1"
      bind:this={previewBox}
      on:click|self={closePreview}
      on:keydown={(e) => {
        trapTab(e, previewBox)
        if (e.key === 'Escape') closePreview()
      }}
    >
      <div class="side">
        <img src={previewSong.art} alt={previewSong.album} />
        <div class="meta">
          <div class="names">
            <strong>{previewSong.title}</strong>
            <span class="muted">{previewSong.artist}</span>
          </div>
        </div>
        <svg class="string" class:wave={!pausedNow} viewBox="0 0 120 20" preserveAspectRatio="none" aria-hidden="true">
          <path bind:this={playerPath} d="M0,10 L120,10" />
        </svg>
        <div class="pcontrols">
          <button class="btn iconbtn" on:click={() => step(-1)} aria-label="Previous song"><SkipBack size={20} /></button>
          <button class="btn iconbtn" on:click={togglePause} aria-label="Pause or resume">
            {#if pausedNow}<Play size={20} />{:else}<Pause size={20} />{/if}
          </button>
          <button class="btn iconbtn" on:click={() => step(1)} aria-label="Next song"><SkipForward size={20} /></button>
          <button class="btn iconbtn" on:click={closePreview} aria-label="Close preview"><X size={20} /></button>
        </div>
      </div>
    </div>
  {/if}

  <!-- one element for every preview: a recreated one loses the audio graph -->
  <audio
    bind:this={playerEl}
    src={previewSong ? `/api/audio/${previewSong.id}?start=${(previewSong.cue || 0).toFixed(1)}` : null}
    on:loadedmetadata={seekPlayer}
    on:canplay={seekPlayer}
    on:play={() => (pausedNow = false)}
    on:pause={() => (pausedNow = true)}
    on:ended={() => (pausedNow = true)}
  ></audio>

  {#if findTarget}
    <div
      class="overlay"
      role="dialog"
      aria-modal="true"
      aria-label="Find the Jellyfin match"
      tabindex="-1"
      bind:this={findBox}
      on:click|self={closeFind}
      on:keydown={(e) => {
        trapTab(e, findBox)
        if (e.key === 'Escape') closeFind()
      }}
    >
      <div class="card findcard">
        <div>
          <h2>{findTarget.song ? 'Match this song in Jellyfin' : 'Match a song'}</h2>
          <p class="muted">
            {meta(
              findTarget.title,
              findTarget.artist,
              findTarget.song && trackLabel(findTarget.song) ? `track ${trackLabel(findTarget.song)}` : '',
            )}
          </p>
        </div>

        <div class="field">
          <label for="findq">Search Jellyfin</label>
          <input
            id="findq"
            bind:this={findInput}
            bind:value={findQuery}
            on:input={queueFind}
            placeholder="Title, artist, album…"
          />
        </div>

        {#if findErr}<p class="error" role="alert">{findErr}</p>{/if}

        <div class="findresults">
          {#each findResults as r (r.jf_id)}
            <button class="result" on:click={() => pickFind(r.jf_id)}>
              <span>
                {#if trackLabel(r)}<span class="trk">{trackLabel(r)}</span>{/if}{r.title}
              </span>
              <span class="muted">{meta(r.artist, r.album)}</span>
            </button>
          {:else}
            <p class="muted">
              {findBusy ? 'Searching…' : findQuery.trim().length < 2 ? 'Type at least 2 characters.' : 'Nothing found in Jellyfin.'}
            </p>
          {/each}
        </div>

        <div class="row findactions">
          <button class="btn" type="button" on:click={closeFind}>Cancel</button>
          {#if findTarget.song}
            <p class="muted hint">Keeps rating and matches.</p>
          {:else}
            <button
              class="btn danger"
              type="button"
              on:click={() => {
                dismissUnmatched(findTarget.unmatched)
                closeFind()
              }}
            >
              Dismiss track
            </button>
          {/if}
        </div>
      </div>
    </div>
  {/if}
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
  .short {
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
    margin-top: 14px;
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
  /* a grid, not flex: a nowrap stats line must never squeeze the title */
  .pool li {
    display: grid;
    grid-template-columns: 40px minmax(0, 1fr) auto auto auto;
    align-items: center;
    gap: 12px;
    padding: 6px 0;
  }
  .pool li + li,
  .ranklist li + li {
    border-top: 1px solid var(--line);
  }
  .ranklist li {
    padding: 0;
  }
  .rowbtn {
    display: grid;
    grid-template-columns: 2em 40px minmax(0, 1fr) auto;
    align-items: center;
    gap: 12px;
    width: 100%;
    padding: 6px 0;
    text-align: left;
    cursor: pointer;
  }
  .titles {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-width: 0;
  }
  .titles span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .trk {
    color: var(--muted);
    font-variant-numeric: tabular-nums;
    margin-right: 6px;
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
  .stats {
    display: flex;
    gap: 12px;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }
  .goal {
    font-size: 13px;
    margin-top: 8px;
    font-variant-numeric: tabular-nums;
  }
  .goal .count {
    color: var(--ink);
    margin-left: 8px;
  }
  summary {
    cursor: pointer;
    font-weight: 600;
    margin-bottom: 14px;
    display: flex;
    align-items: baseline;
    flex-wrap: wrap;
    gap: 2px 14px;
  }
  .actions {
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
  }
  .situational {
    display: flex;
    justify-content: flex-end;
    gap: 10px;
    margin-top: 14px;
  }
  .emptystate {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 12px;
    padding: 8px 0;
  }
  .emptystate .btn.primary {
    min-height: 44px;
    padding: 10px 24px;
    font-size: 15px;
  }
  .situational .btn {
    font-size: 13px;
    padding: 6px 12px;
    opacity: 0.75;
  }
  .ranklist li.playing .titles span:first-child {
    color: var(--accent);
  }
  .umblock {
    margin-bottom: 14px;
  }
  .umblock summary {
    font-weight: 400;
    color: var(--muted);
  }
  .umblock summary:hover,
  .umblock summary:hover .chev {
    color: var(--ink);
  }
  /* a summary states its own open state, so the chevron must too */
  .chev {
    display: inline-flex;
    flex-shrink: 0;
    margin-left: auto;
    color: var(--muted);
    transition: transform 0.15s ease;
  }
  .facts .chev {
    margin-left: 16px;
  }
  details[open] > summary .chev {
    transform: rotate(180deg);
  }
  .umrow {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 6px 0;
  }
  /* report rows wrap their text: an ellipsed album cannot tell recordings apart */
  .umrow .titles span {
    overflow: visible;
    text-overflow: clip;
    white-space: normal;
  }
  .umrow .pin {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .pinlabel {
    font-size: 12px;
    color: var(--muted);
  }
  .arrow {
    color: var(--muted);
    flex-shrink: 0;
  }
  .actions {
    flex-shrink: 0;
    margin-left: auto;
  }
  .actions .btn {
    min-height: 44px;
  }
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.72);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 20;
    padding: 16px;
  }
  .findcard {
    width: min(560px, 100%);
    max-height: 82vh;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .findcard h2 {
    margin: 0 0 4px;
    font-size: 16px;
  }
  .findcard p {
    margin: 0;
  }
  .findresults {
    display: flex;
    flex-direction: column;
    gap: 2px;
    overflow: auto;
    min-height: 80px;
  }
  .findactions {
    justify-content: flex-end;
    align-items: center;
  }
  .findactions .hint {
    margin-right: auto;
    font-size: 13px;
  }
  .pov {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.72);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 20;
    padding: 16px;
  }
  .side {
    position: relative;
    width: min(560px, 100%);
    aspect-ratio: 1;
    max-height: 82vh;
    border-radius: 14px;
    overflow: hidden;
    box-shadow: 0 12px 48px rgba(0, 0, 0, 0.5);
  }
  .side img {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    object-fit: cover;
  }
  .side .meta {
    position: absolute;
    inset: auto 0 0 0;
    display: flex;
    align-items: flex-end;
    justify-content: space-between;
    gap: 12px;
    padding: 48px 20px 20px;
    background: linear-gradient(transparent, rgba(0, 0, 0, 0.75));
    text-align: left;
  }
  .side .names {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .side .names strong,
  .side .names span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .side .names strong {
    font-size: clamp(14px, 4vw, 17px);
  }
  .pcontrols {
    position: absolute;
    top: 12px;
    right: 12px;
    display: flex;
    gap: 8px;
  }
  /* square icon targets: .btn padding would push the glyph off centre */
  .iconbtn {
    width: 44px;
    height: 44px;
    padding: 0;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
  }
  .string {
    position: absolute;
    left: 0;
    right: 0;
    bottom: 0;
    width: 100%;
    height: 16px;
    opacity: 0.4;
    transition: opacity 0.3s ease;
  }
  .string.wave {
    opacity: 1;
  }
  .string path {
    fill: none;
    stroke: var(--accent);
    stroke-width: 2;
    vector-effect: non-scaling-stroke;
  }
  audio {
    display: none;
  }
  a.btn {
    text-decoration: none;
    display: inline-block;
    color: var(--ink);
  }
  /* a phone cannot fit the row on one line: the meta drops under the title
     instead of squeezing it to two characters */
  @media (max-width: 640px) {
    .rowbtn {
      grid-template-columns: 2em 40px minmax(0, 1fr);
      row-gap: 2px;
    }
    .rowbtn .stats {
      grid-column: 3;
      grid-row: 2;
      font-size: 12px;
    }
    .pool li {
      grid-template-columns: 40px minmax(0, 1fr) auto auto;
      row-gap: 2px;
    }
    .pool li .plays {
      grid-column: 2;
      grid-row: 2;
      font-size: 12px;
    }
    .actions {
      width: 100%;
    }
    .actions .btn {
      flex: 1;
      text-align: center;
    }
  }
</style>
