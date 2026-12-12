<script>
  import { createEventDispatcher, onDestroy, onMount } from 'svelte'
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
  // than the song) are already offset server-side and are left alone.
  function seekToStart(e, song) {
    const el = e.target
    if (!song || !song.startSec || el.duration === 0) return
    const full = song.duration_ms / 1000
    if (el.duration >= full - 5) el.currentTime = song.startSec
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
    el?.play().catch(() => {})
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
    if (keepSide) {
      // winner stays on its side; the opponent takes the other half
      const opp = m.left.id === pin ? m.right : m.left
      opp.src = srcFor(opp)
      if (keepSide === 'left') right = opp
      else left = opp
    } else {
      left = { ...m.left, src: srcFor(m.left) }
      right = { ...m.right, src: srcFor(m.right) }
      pauseAll()
      // a match chooses a side at random to play first
      hintSide = Math.random() < 0.5 ? 'left' : 'right'
    }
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
      await loadMatch(winner, side, [left.id, right.id])
    } else {
      await loadMatch(0, null, [left.id, right.id])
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
      await api(`/api/lists/${list.id}/undo`, { method: 'POST' })
      matches = Math.max(0, matches - 1)
      streak = 0
      await loadMatch()
    } catch (e) {
      err = e.message
    }
    busy = false
  }

  async function finishNow() {
    if (!confirm('Lock this list as finished?')) return
    await api(`/api/lists/${list.id}/finish`, { method: 'POST' })
    pauseAll()
    dispatch('finished')
  }

  function onKey(e) {
    if (e.target.tagName === 'INPUT') return
    switch (e.key) {
      case 'ArrowLeft': choose('left'); break
      case 'ArrowRight': choose('right'); break
      case 's': case 'S': skip(); break
      case 't': case 'T': choose('tie'); break
      case 'u': case 'U': undo(); break
      case 'Escape': pauseAll(); dispatch('exit'); break
    }
  }

  // touch: horizontal swipe picks the winner, swipe down skips
  let touch = null
  function onTouchStart(e) {
    const t = e.changedTouches[0]
    touch = { x: t.clientX, y: t.clientY }
  }
  function onTouchEnd(e) {
    if (!touch) return
    const t = e.changedTouches[0]
    const dx = t.clientX - touch.x
    const dy = t.clientY - touch.y
    touch = null
    if (Math.abs(dx) > 60 && Math.abs(dx) > Math.abs(dy)) {
      choose(dx < 0 ? 'left' : 'right')
    } else if (dy > 60 && Math.abs(dy) > Math.abs(dx)) {
      skip()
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
      <button class="btn small" on:click={finishNow}>Finish</button>
    </span>
  </header>

  <main
    on:touchstart={onTouchStart}
    on:touchend={onTouchEnd}
  >
    <button class="half" class.dim={playing === 'right'} on:click={() => playSide('left')} aria-label={left ? `Play ${left.title}` : 'Play left song'}>
      {#if left}
        <img src={left.art} alt={left.album} />
        <div class="meta">
          <div class="names"><strong>{left.title}</strong><span class="muted">{left.artist}</span></div>
          {#if playing === 'left'}
            <span class="eq" aria-hidden="true"><i></i><i></i><i></i></span>
          {:else if hintSide === 'left'}
            <span class="play-hint">▶ play</span>
          {/if}
        </div>
      {/if}
    </button>
    <button class="half" class.dim={playing === 'left'} on:click={() => playSide('right')} aria-label={right ? `Play ${right.title}` : 'Play right song'}>
      {#if right}
        <img src={right.art} alt={right.album} />
        <div class="meta">
          <div class="names"><strong>{right.title}</strong><span class="muted">{right.artist}</span></div>
          {#if playing === 'right'}
            <span class="eq" aria-hidden="true"><i></i><i></i><i></i></span>
          {:else if hintSide === 'right'}
            <span class="play-hint">▶ play</span>
          {/if}
        </div>
      {/if}
    </button>
  </main>

  <audio bind:this={leftEl} src={left?.src} preload="none" on:loadedmetadata={(e) => seekToStart(e, left)} />
  <audio bind:this={rightEl} src={right?.src} preload="none" on:loadedmetadata={(e) => seekToStart(e, right)} />

  <footer>
    <p class="muted hint">tap to play · swipe or ←/→ to pick the winner · ↓ or S skip · T tie · U undo</p>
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
    transition: opacity 0.3s ease;
  }
  .half.dim {
    opacity: 0.75;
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
