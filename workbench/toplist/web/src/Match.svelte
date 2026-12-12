<script>
  import { createEventDispatcher, onDestroy, onMount, tick } from 'svelte'
  import { api } from './api.js'

  const dispatch = createEventDispatcher()

  export let list

  let left = null
  let right = null
  let leftEl = null
  let rightEl = null
  let playing = null // 'left' | 'right'
  let hintSide = null // side suggested to play first
  let busy = false
  let err = ''
  let matches = list.matches || 0
  let streak = list.stable_streak || 0

  // the equalizer reflects the playing side's real state
  let pausedNow = true
  let winningSide = null

  const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

  function syncPaused() {
    const el = playing === 'left' ? leftEl : playing === 'right' ? rightEl : null
    pausedNow = el ? el.paused : true
  }

  // prefetched songs held as object URLs: instant play, instant seek
  const blobCache = new Map()
  const BLOB_CACHE_MAX = 4

  function useCached() {
    // direct component-property assignments so Svelte flushes the new src
    if (left && blobCache.has(left.id) && leftEl && leftEl.paused) {
      left.src = blobCache.get(left.id)
    }
    if (right && blobCache.has(right.id) && rightEl && rightEl.paused) {
      right.src = blobCache.get(right.id)
    }
  }

  async function prefetch(song) {
    if (!song || blobCache.has(song.id)) return

    try {
      const res = await fetch(`/api/audio/${song.id}?start=0`)
      if (!res.ok) return

      const blob = await res.blob()
      if (blob.size < 1024) return

      const url = URL.createObjectURL(blob)
      blobCache.set(song.id, url)

      const inUse = new Set([left?.id, right?.id])
      for (const [id, u] of blobCache) {
        if (blobCache.size <= BLOB_CACHE_MAX) break
        if (!inUse.has(id)) {
          blobCache.delete(id)
          URL.revokeObjectURL(u)
        }
      }

      useCached()
    } catch {
      // prefetch failed; streaming from the proxy still works
    }
  }

  onMount(async () => {
    addEventListener('keydown', onKey)
    await loadMatch()
  })

  onDestroy(() => {
    removeEventListener('keydown', onKey)
  })

  function srcFor(song) {
    // start around the middle of the song
    const dur = song.duration_ms / 1000
    const start = dur > 30 ? dur * (0.4 + Math.random() * 0.2) : 0
    song.startSec = start
    return `/api/audio/${song.id}?start=${start.toFixed(1)}`
  }

  // Jellyfin direct play ignores the server-side start offset and sends the
  // whole file; seek to the stored start then. Transcoded streams (shorter
  // than the song) are already offset server-side and are left alone. The
  // seek retries on canplay in case the loadedmetadata one did not stick.
  function seekToStart(e, song) {
    const el = e.target
    if (!song || song.didSeek || !song.startSec || el.duration === 0) return
    const full = song.duration_ms / 1000
    if (el.duration < full - 5) return
    el.currentTime = song.startSec
    song.didSeek = true
  }

  function pauseAll() {
    leftEl?.pause()
    rightEl?.pause()
    playing = null
  }

  function playSide(side) {
    const el = side === 'left' ? leftEl : rightEl
    const other = side === 'left' ? rightEl : leftEl
    other?.pause()
    el?.play().catch((why) => console.warn('play blocked:', why.name))
    playing = side
    hintSide = null
  }

  async function loadMatch(pin = 0, keepSide = null, avoidPair = null) {
    err = ''
    const params = new URLSearchParams()
    if (pin) params.set('pin', pin)
    if (avoidPair) params.set('avoid', avoidPair.join(','))
    const q = params.toString()
    let m
    try {
      m = await api(`/api/lists/${list.id}/match${q ? '?' + q : ''}`)
    } catch (e) {
      err = e.message
      return
    }
    // a refused pin (champion has outgrown the arena) means a fresh pair
    if (keepSide && (m.left.id === pin || m.right.id === pin)) {
      // winner stays on its side; the opponent takes the other half
      const opp = m.left.id === pin ? m.right : m.left
      opp.src = srcFor(opp)
      if (keepSide === 'left') right = opp
      else left = opp
    } else {
      left = { ...m.left }
      right = { ...m.right }
      // srcFor stores the mid-song start on the object being played; the
      // spread above must run before it or startSec never lands
      left.src = srcFor(left)
      right.src = srcFor(right)
      // a match chooses a side at random to play first; the gesture that
      // opened this view carries over, so autoplay is allowed. The DOM must
      // flush the new src before play(), or play() hits an empty element.
      hintSide = Math.random() < 0.5 ? 'left' : 'right'
      await tick()
      playSide(hintSide)
    }

    // upgrade to prefetched copies where the cache has them, and warm the rest
    useCached()
    prefetch(left)
    prefetch(right)
  }

  async function choose(side) {
    if (busy || !left || !right) return
    busy = true
    const winner = side === 'tie' ? 0 : side === 'left' ? left.id : right.id
    let res
    try {
      res = await api(`/api/lists/${list.id}/match`, {
        method: 'POST',
        body: { left: left.id, right: right.id, winner },
      })
    } catch (e) {
      err = e.message
      busy = false
      return
    }
    matches = res.matches
    streak = res.stable_streak
    if (res.done) {
      pauseAll()
      dispatch('finished')
      busy = false
      return
    }
    if (side !== 'tie') {
      // winner keeps playing; loser's half gets the next opponent
      const loserEl = side === 'left' ? rightEl : leftEl
      loserEl?.pause()
      if (playing !== side) playSide(side)

      // small win flourish, overlapped with the next-match fetch
      winningSide = side
      await Promise.all([loadMatch(winner, side, [left.id, right.id]), sleep(500)])
      winningSide = null
    } else {
      winningSide = 'tie'
      await Promise.all([loadMatch(0, null, [left.id, right.id]), sleep(400)])
      winningSide = null
    }
    busy = false
  }

  async function skip() {
    if (busy || !left) return
    busy = true
    await loadMatch(0, null, [left.id, right.id])
    busy = false
  }

  async function undo() {
    if (busy) return
    busy = true
    try {
      // the server returns the dropped pair so the same match shows again
      const res = await api(`/api/lists/${list.id}/undo`, { method: 'POST' })
      matches = Math.max(0, matches - 1)
      streak = 0
      pauseAll()
      if (res?.left?.id && res?.right?.id) {
        left = { ...res.left }
        right = { ...res.right }
        left.src = srcFor(left)
        right.src = srcFor(right)
        hintSide = null
        useCached()
        prefetch(left)
        prefetch(right)
      } else {
        await loadMatch()
      }
    } catch (e) {
      err = e.message
    }
    busy = false
  }

  let armedFinish = false
  let armTimer = null

  function finishNow() {
    if (!armedFinish) {
      armedFinish = true
      clearTimeout(armTimer)
      armTimer = setTimeout(() => (armedFinish = false), 4000)

      return
    }

    clearTimeout(armTimer)
    armedFinish = false
    api(`/api/lists/${list.id}/finish`, { method: 'POST' }).then(() => {
      pauseAll()
      dispatch('finished')
    })
  }

  // space pauses the playing side, resumes it, or plays the suggested side
  function togglePause() {
    const el = playing === 'left' ? leftEl : playing === 'right' ? rightEl : null
    if (el && !el.paused) {
      el.pause()

      return
    }
    if (el) {
      el.play().catch(() => {})

      return
    }
    playSide(hintSide || 'left')
  }

  function onKey(e) {
    if (e.target.tagName === 'INPUT') return
    switch (e.key) {
      case 'ArrowLeft':
        tapSide('left')
        break
      case 'ArrowRight':
        tapSide('right')
        break
      case ' ':
        e.preventDefault()
        togglePause()
        break
      case 's': case 'S': skip(); break
      case 't': case 'T': choose('tie'); break
      case 'u': case 'U': undo(); break
      case 'Escape': pauseAll(); dispatch('exit'); break
    }
  }

  // tap (or arrow) plays a side; tapping the playing side chooses the winner
  function tapSide(side) {
    if (playing === side) {
      // a paused side resumes instead of being chosen
      pausedNow ? togglePause() : choose(side)
    } else {
      playSide(side)
    }
  }
</script>

<div class="match">
  <header>
    <button class="muted" on:click={() => { pauseAll(); dispatch('exit') }}>✕ Exit</button>
    <span class="muted">{list.name} · match {matches + 1}{#if list.status === 'active'} · stable {streak}/{list.stable_limit}{/if}</span>
    <span class="controls">
      <button class="btn small" on:click={undo} title="Undo last match (U)">Undo</button>
      <button class="btn small" on:click={() => choose('tie')} title="Tie (T)">Tie</button>
      <button class="btn small" on:click={skip} title="Skip (S)">Skip</button>
      <button class="btn small" class:danger={armedFinish} on:click={finishNow}>{armedFinish ? 'Lock it in?' : 'Finish'}</button>
    </span>
  </header>

  <main>
    <button
      class="half"
      class:dim={playing === 'right'}
      class:live={playing === 'left' && !pausedNow}
      class:win={winningSide === 'left' || winningSide === 'tie'}
      on:click={() => tapSide('left')}
      aria-label={left ? `Play ${left.title}` : 'Play left song'}
    >
      {#if left}
        <img src={left.art} alt={left.album} />
        <div class="meta">
          <div class="names"><strong>{left.title}</strong><span class="muted">{left.artist}</span></div>
          {#if playing === 'left' && !pausedNow}
            <span class="eq" aria-hidden="true"><i></i><i></i><i></i></span>
          {:else if playing === 'left' && pausedNow}
            <span class="eq paused" aria-hidden="true"><i></i><i></i><i></i></span>
          {:else if hintSide === 'left'}
            <span class="play-hint">▶ play</span>
          {/if}
        </div>
      {/if}
    </button>
    <button
      class="half"
      class:dim={playing === 'left'}
      class:live={playing === 'right' && !pausedNow}
      class:win={winningSide === 'right' || winningSide === 'tie'}
      on:click={() => tapSide('right')}
      aria-label={right ? `Play ${right.title}` : 'Play right song'}
    >
      {#if right}
        <img src={right.art} alt={right.album} />
        <div class="meta">
          <div class="names"><strong>{right.title}</strong><span class="muted">{right.artist}</span></div>
          {#if playing === 'right' && !pausedNow}
            <span class="eq" aria-hidden="true"><i></i><i></i><i></i></span>
          {:else if playing === 'right' && pausedNow}
            <span class="eq paused" aria-hidden="true"><i></i><i></i><i></i></span>
          {:else if hintSide === 'right'}
            <span class="play-hint">▶ play</span>
          {/if}
        </div>
      {/if}
    </button>
  </main>

  <audio
    bind:this={leftEl}
    src={left?.src}
    preload="none"
    on:loadedmetadata={(e) => seekToStart(e, left)}
    on:canplay={(e) => seekToStart(e, left)}
    on:play={syncPaused}
    on:pause={syncPaused}
    on:ended={syncPaused}
  />
  <audio
    bind:this={rightEl}
    src={right?.src}
    preload="none"
    on:loadedmetadata={(e) => seekToStart(e, right)}
    on:canplay={(e) => seekToStart(e, right)}
    on:play={syncPaused}
    on:pause={syncPaused}
    on:ended={syncPaused}
  />

  <footer>
    <p class="muted hint">tap a side to play it, tap again to keep it · ←/→ same · space pause · S skip · T tie · U undo</p>
    <p class="error">{err}</p>
  </footer>
</div>

<style>
  .match {
    height: 100%;
    display: flex;
    flex-direction: column;
  }
  header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 10px 16px;
    font-size: 14px;
  }
  .controls {
    display: flex;
    gap: 8px;
  }
  .small {
    padding: 6px 12px;
    font-size: 13px;
  }
  main {
    flex: 1;
    display: flex;
    min-height: 0;
  }
  .half {
    flex: 1;
    position: relative;
    overflow: hidden;
    transition:
      opacity 0.6s ease,
      filter 0.6s ease;
  }
  .half.dim {
    opacity: 0.45;
    filter: saturate(0.75);
  }
  .half.live {
    animation: breathe 3s ease-in-out infinite;
  }
  @keyframes breathe {
    0%, 100% {
      filter: brightness(1);
    }
    50% {
      filter: brightness(1.14);
    }
  }
  .half img {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    object-fit: cover;
    transition: transform 0.4s ease;
  }
  .half:hover img {
    transform: scale(1.02);
  }
  .meta {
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
  .names {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .names strong {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: 17px;
  }
  .play-hint {
    color: var(--accent);
    font-size: 14px;
    animation: pulse 1.6s ease-in-out infinite;
    white-space: nowrap;
  }
  @keyframes pulse {
    0%, 100% { opacity: 1; }
    50% { opacity: 0.4; }
  }
  .eq {
    display: inline-flex;
    gap: 3px;
    align-items: flex-end;
    height: 18px;
  }
  .eq i {
    width: 3px;
    background: var(--accent);
    border-radius: 2px;
    animation: bounce 1s ease-in-out infinite;
  }
  .eq i:nth-child(1) { height: 60%; }
  .eq i:nth-child(2) { height: 100%; animation-delay: 0.15s; }
  .eq i:nth-child(3) { height: 40%; animation-delay: 0.3s; }
  @keyframes bounce {
    0%, 100% { transform: scaleY(0.6); }
    50% { transform: scaleY(1); }
  }
  .eq.paused i {
    animation-play-state: paused;
    transform: scaleY(0.35);
    opacity: 0.5;
  }
  .half.win img {
    animation: winglow 0.5s ease;
  }
  .half.win::after {
    content: '';
    position: absolute;
    inset: 0;
    border: 3px solid var(--accent);
    animation: winring 0.5s ease forwards;
  }
  @keyframes winglow {
    0%, 100% { transform: scale(1); }
    30% { transform: scale(1.05); filter: brightness(1.3); }
  }
  @keyframes winring {
    0% { opacity: 0.9; }
    100% { opacity: 0; }
  }
  footer {
    padding: 8px 16px 12px;
    text-align: center;
  }
  .hint,
  .error {
    margin: 0;
    font-size: 13px;
  }
  audio {
    display: none;
  }
  @media (max-width: 640px) {
    main {
      flex-direction: column;
    }
    .half:first-child {
      border-bottom: 2px solid var(--bg);
    }
  }
</style>
