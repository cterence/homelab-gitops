<script>
  import { createEventDispatcher, onDestroy, onMount, tick } from 'svelte'
  import { CircleHelp, Equal, Pause, Play, SkipForward, Trophy, Undo2, X } from '@lucide/svelte'
  import { api } from './api.js'
  import { needsSeek } from './playback.js'
  import { mark } from './debug.js'

  const dispatch = createEventDispatcher()

  export let list

  let left = null
  let right = null
  let playing = null // 'left' | 'right'
  let busy = false
  let swapping = false
  let err = ''
  let matches = list.matches || 0
  let streak = list.stable_streak || 0

  // the equalizer reflects the playing side's real state
  let pausedNow = true
  let pausing = false
  let winningSide = null
  let audioBlocked = false
  let celebrating = false
  let showHelp = false

  // two decks of audio elements: the active one plays the current pair,
  // the idle one loads the next pair silently so the audible handoff is a
  // crossfade and never a cut
  const decks = [{ left: null, right: null }, { left: null, right: null }]
  const els = [[null, null], [null, null]] // els[deck][0=left, 1=right]
  let activeDeck = 0

  const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
  const reducedMotion = matchMedia('(prefers-reduced-motion: reduce)').matches

  function playingEl() {
    if (playing !== 'left' && playing !== 'right') return null

    return els[activeDeck][playing === 'left' ? 0 : 1]
  }

  function syncPaused() {
    // the audio still reports playing while a pause fades out
    if (pausing) return

    const el = playingEl()
    pausedNow = el ? el.paused : true
  }

  // the server peeks the next pair when a result is recorded; its art
  // downloads while the current match plays so the advance is instant
  let peek = null

  // match-screen art width: half a phone screen needs far less than the
  // original. the tiny thumbnail doubles as the blur-up placeholder.
  const ART_W = 600

  function artSrc(song, w) {
    return `${song.art}?w=${w}`
  }



  // the browser caches art responses (immutable, 24h); decoding ahead of the
  // swap paints the next cover from the decoded bitmap, not over old pixels.
  // both sizes are warmed: the thumbnail feeds the blur-up backdrop.
  function warmArt(song) {
    if (song?.art) {
      for (const w of [80, ART_W]) {
        const img = new Image()
        const start = performance.now()
        img.src = artSrc(song, w)
        img.decode()
          .then(() => mark('art:warmed', { id: song.id, w, ms: Math.round(performance.now() - start) }))
          .catch(() => {})
      }
    }
  }

  onMount(async () => {
    addEventListener('keydown', onKey)
    drawRaf = requestAnimationFrame(drawStrings)
    await loadMatch()
  })

  onDestroy(() => {
    removeEventListener('keydown', onKey)
    cancelAnimationFrame(drawRaf)
    cancelAnimationFrame(fadeRaf)
    clearTimeout(pauseTimer)
    audioCtx?.close().catch(() => {})
  })

  // mid-song start: the server seeks before streaming, so no full-file
  // download is needed. a random cue in the 25-75% window so repeats never
  // start the same.
  function withSrc(song) {
    const s = { ...song }
    const dur = s.duration_ms / 1000
    s.startSec = dur > 30 ? dur * (0.25 + Math.random() * 0.5) : 0
    s.src = `/api/audio/${s.id}?start=${s.startSec.toFixed(1)}`

    return s
  }

  // needsSeek holds the rule; the retry on canplay covers a loadedmetadata
  // seek that did not stick
  function seekToStart(e, song) {
    const el = e.target
    if (!song) return
    if (!needsSeek({ duration: el.duration, fullSeconds: song.duration_ms / 1000, startSec: song.startSec, didSeek: song.didSeek }))
      return
    el.currentTime = song.startSec
    song.didSeek = true
  }

  function pauseAll() {
    for (const pair of els) {
      for (const el of pair) el?.pause()
    }
    playing = null
  }

  const FADE_MS = 200
  let fadeRaf = 0

  // ramp every element's volume toward the selected deck side (null = silence)
  function crossfade(deckIdx, side) {
    cancelAnimationFrame(fadeRaf)
    const start = performance.now()
    const from = els.map((pair) => pair.map((el) => el?.volume ?? 0))
    const step = () => {
      const t = Math.min(1, (performance.now() - start) / FADE_MS)
      for (let d = 0; d < els.length; d++) {
        for (let s = 0; s < 2; s++) {
          const el = els[d][s]
          if (!el) continue
          const on = d === deckIdx && ((s === 0 && side === 'left') || (s === 1 && side === 'right'))
          el.volume = on ? from[d][s] + (1 - from[d][s]) * t : from[d][s] * (1 - t)
        }
      }
      if (t < 1) fadeRaf = requestAnimationFrame(step)
    }
    fadeRaf = requestAnimationFrame(step)
  }

  function playSide(side) {
    const idx = side === 'left' ? 0 : 1
    const otherIdx = 1 - idx
    const el = els[activeDeck][idx]
    const other = els[activeDeck][otherIdx]

    // lazy src: the non-playing side has no src until first tap, so it
    // costs zero bandwidth while the other side plays.
    if (!el.getAttribute('src')) {
      el.src = decks[activeDeck][side].src
      el.preload = 'auto'
      el.load()
    }

    el.play()
      .then(() => { audioBlocked = false })
      .catch((why) => {
        // fresh page load: the browser blocks audio until a user gesture
        if (why?.name === 'NotAllowedError') audioBlocked = true
        console.warn('play blocked:', why.name)
      })

    // pause the previous side once the crossfade completes, stopping its
    // download. the closure reads the live `playing` so a quick re-tap
    // back to this side keeps it playing.
    if (other && !other.paused) {
      setTimeout(() => {
        if (playing !== (otherIdx === 0 ? 'left' : 'right')) other.pause()
      }, FADE_MS + 50)
    }

    playing = side
    crossfade(activeDeck, side)
    // the string reads the live signal; build the graph inside the gesture,
    // a suspended context would silence playback entirely
    ensureAudioGraph()
  }

  // autoplay was refused on load: the first tap is the gesture that unlocks audio
  function startAudio() {
    playSide(playing || 'left')
  }

  // real waveform: the playing side's audio drives its string
  let audioCtx = null
  const analysers = new Map()
  const waveBuf = new Uint8Array(1024)
  let leftPath = null
  let rightPath = null
  let drawRaf = 0

  function ensureAudioGraph() {
    if (!audioCtx) audioCtx = new AudioContext()

    for (const pair of els) {
      for (const el of pair) {
        if (!el || analysers.has(el)) continue
        const src = audioCtx.createMediaElementSource(el)
        const an = audioCtx.createAnalyser()
        an.fftSize = waveBuf.length
        src.connect(an).connect(audioCtx.destination)
        analysers.set(el, an)
      }
    }

    if (audioCtx.state === 'suspended') audioCtx.resume().catch(() => {})
  }

  function drawStrings() {
    if (reducedMotion) return // the flat string still shows the playing side
    drawRaf = requestAnimationFrame(drawStrings)
    for (const [side, path, idx] of [['left', leftPath, 0], ['right', rightPath, 1]]) {
      if (!path) continue
      const el = els[activeDeck][idx]
      if (playing === side && !pausedNow && audioCtx && el && analysers.has(el)) {
        analysers.get(el).getByteTimeDomainData(waveBuf)
        const N = 64
        let d = ''
        for (let i = 0; i < N; i++) {
          const v = waveBuf[Math.floor((i * waveBuf.length) / N)] / 128 - 1
          d += (i === 0 ? 'M' : 'L') + ((i * 120) / (N - 1)).toFixed(1) + ',' + Math.max(1, Math.min(19, 10 - v * 16)).toFixed(1)
        }
        path.setAttribute('d', d)
      } else {
        path.setAttribute('d', 'M0,10 L120,10')
      }
    }
  }

  async function loadMatch(avoidPair = null) {
    err = ''
    let m = peek
    peek = null
    if (!m) {
      const params = new URLSearchParams()
      if (avoidPair) params.set('avoid', avoidPair.join(','))
      const q = params.toString()
      try {
        m = await api(`/api/lists/${list.id}/match${q ? '?' + q : ''}`)
      } catch (e) {
        err = e.message

        return
      }
    }
    warmArt(m.left)
    warmArt(m.right)
    await presentPair(m)
  }

  async function presentPair(m) {
    mark('pair:start')
    const next = left === null ? activeDeck : 1 - activeDeck
    const oldDeck = activeDeck

    // build the pair on the idle deck: blob copy when cached, stream otherwise
    decks[next] = { left: withSrc(m.left), right: withSrc(m.right) }
    await tick() // flush the new srcs into the idle deck's elements
    mark('pair:tick-done')

    const elL = els[next][0]
    const elR = els[next][1]

    // clear both srcs first: this deck was active before and its elements
    // still hold the previous pair's URLs. without this, playSide sees a
    // non-empty src and keeps the stale one — wrong song plays.
    for (const el of [elL, elR]) {
      if (!el) continue
      el.pause()
      el.removeAttribute('src')
      el.load()
      el.volume = 0
    }
    ensureAudioGraph()

    // Determine the playing side NOW so only that side gets a src and
    // starts buffering during the fade. the other side gets its src on
    // first tap — setting both srcs made both download simultaneously.
    const firstSide = Math.random() < 0.5 ? 'left' : 'right'
    const firstIdx = firstSide === 'left' ? 0 : 1
    const firstEl = firstIdx === 0 ? elL : elR
    if (firstEl) {
      firstEl.src = decks[next][firstSide].src
      firstEl.preload = 'auto'
      firstEl.load()
    }
    mark('pair:src-set')

    // fade out the old pair first, swap covers while invisible, then start
    // the new audio as the new covers fade in. starting audio before the
    // swap is what showed stale covers over new sound.
    mark('pair:fade-out-start')
    swapping = true
    await sleep(FADE_MS)
    mark('pair:swap')
    left = decks[next].left
    right = decks[next].right
    activeDeck = next
    playing = firstSide

    if (firstEl) {
      firstEl.play()
        .then(() => { audioBlocked = false; mark('pair:audio-playing') })
        .catch((why) => {
          if (why?.name === 'NotAllowedError') audioBlocked = true
          console.warn('play blocked:', why.name)
        })
    }
    pausedNow = false
    swapping = false
    mark('pair:fade-in-start')
    crossfade(next, playing)

    // clear the old deck's srcs so the browser stops any in-flight download
    if (oldDeck !== next) {
      for (const el of els[oldDeck]) {
        if (el) { el.pause(); el.removeAttribute('src'); el.load() }
      }
    }

  }

  async function choose(side) {
    if (busy || !left || !right) return
    busy = true
    mark('choose:start', { side })
    const winner = side === 'tie' ? 0 : side === 'left' ? left.id : right.id
    let res
    try {
      res = await api(`/api/lists/${list.id}/match`, {
        method: 'POST',
        body: { left: left.id, right: right.id, winner },
      })
      mark('choose:post-done')
    } catch (e) {
      err = e.message
      busy = false
      return
    }
    matches = res.matches
    streak = res.stable_streak
    if (res.done) {
      pauseAll()
      celebrating = true
      await sleep(1800)
      dispatch('finished')
      busy = false
      return
    }
    // warm the peeked pair's art while the win flourish plays
    peek = res.next || null
    if (peek) {
      mark('choose:warmart-start')
      warmArt(peek.left)
      warmArt(peek.right)
    }
    winningSide = side
    mark('choose:win-start')
    try {
      await Promise.all([loadMatch([left.id, right.id]), sleep(side === 'tie' ? 400 : 500)])
    } catch (e) {
      console.error('choose: loadMatch failed:', e)
      err = e.message
    }
    mark('choose:done')
    winningSide = null
    busy = false
  }

  async function skip() {
    if (busy || !left) return
    busy = true
    try {
      await loadMatch([left.id, right.id])
    } catch (e) {
      console.error('skip: loadMatch failed:', e)
      err = e.message
    }
    busy = false
  }

  async function undo() {
    if (busy) return
    busy = true
    peek = null // the peek belongs to a timeline we are stepping back from
    try {
      // the server returns the dropped pair so the same match shows again
      const res = await api(`/api/lists/${list.id}/undo`, { method: 'POST' })
      matches = Math.max(0, matches - 1)
      streak = 0
      if (res?.left?.id && res?.right?.id) {
        pauseAll()
        const next = 1 - activeDeck
        decks[next] = { left: withSrc(res.left), right: withSrc(res.right) }
        await tick()

        // same stale-src bug as presentPair: clear both, set one explicitly
        const elL = els[next][0]
        const elR = els[next][1]
        for (const el of [elL, elR]) {
          if (!el) continue
          el.pause()
          el.removeAttribute('src')
          el.load()
          el.volume = 0
        }

        const side = Math.random() < 0.5 ? 'left' : 'right'
        const el = side === 'left' ? elL : elR
        if (el) {
          el.src = decks[next][side].src
          el.preload = 'auto'
          el.load()
        }

        swapping = true
        await sleep(FADE_MS)
        activeDeck = next
        left = decks[next].left
        right = decks[next].right
        swapping = false
        pausedNow = false
        playSide(side)
      } else {
        await loadMatch()
      }
    } catch (e) {
      err = e.message
    }
    swapping = false
    busy = false
  }

  // space pauses the playing side, resumes it, or plays the suggested side.
  // Every transition ramps: a hard cut is the one thing the ear notices.
  function togglePause() {
    const el = playingEl()
    if (el && !el.paused) {
      fadeToSilence()
      // a tap during the fade must resume, not pick a winner
      pausing = true
      pausedNow = true

      // park both together so they stay in sync, once they are quiet
      pauseTimer = setTimeout(() => {
        for (const e of els[activeDeck]) e?.pause()

        pausing = false
      }, FADE_MS)

      return
    }
    clearTimeout(pauseTimer)
    pausing = false

    if (el) {
      playSide(playing)

      return
    }
    playSide('left')
  }

  let pauseTimer = 0

  function fadeToSilence() {
    crossfade(-1, playing)
  }

  function onKey(e) {
    // never eat keys meant for a form field or an editable region
    if (e.target.isContentEditable) return
    if (['INPUT', 'SELECT', 'TEXTAREA'].includes(e.target.tagName)) return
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
    <button class="muted exit" on:click={() => { pauseAll(); dispatch('exit') }} title="Exit (Esc)" aria-label="Exit">
      <X size={24} />
    </button>
    <span class="muted counter">
      <strong class="name">{list.name}</strong>
      <span>match {matches + 1}</span>
      {#if list.status === 'active'}<span>stable {streak}/{list.stable_limit}</span>{/if}
    </span>
  </header>

  {#if list.status === 'active'}
    <div class="progress" role="progressbar" aria-valuenow={streak} aria-valuemin={0} aria-valuemax={list.stable_limit}>
      <div class="progress-bar" style={`width: ${(streak / list.stable_limit) * 100}%`}></div>
    </div>
  {/if}

  <main class:swapping>
    {#if !left}
      <div class="loading" role="status" aria-label="Loading first match">
        <span class="spinner"></span>
      </div>
    {:else}
      <button
        class="half"
        class:dim={playing === 'right'}
        class:live={playing === 'left' && !pausedNow}
        class:win={winningSide === 'left' || winningSide === 'tie'}
        on:click={() => tapSide('left')}
        aria-label={left ? `Play ${left.title}` : 'Play left song'}
      >
        {#if left}
          <!-- both keyed together: an unkeyed backdrop keeps painting the
               previous cover until the new thumbnail downloads -->
          {#key left.id}
            <div class="art-bg" style={`background-image: url(${artSrc(left, 80)})`}></div>
            <img src={artSrc(left, ART_W)} alt={left.album} on:load={() => mark('cover:loaded', { side: 'left', id: left.id })} />
          {/key}
          <div class="meta">
            <div class="names"><strong>{left.title}</strong><span class="muted">{left.artist}</span></div>
          </div>
          <svg class="string" class:wave={playing === 'left' && !pausedNow} viewBox="0 0 120 20" preserveAspectRatio="none" aria-hidden="true">
            <path bind:this={leftPath} d="M0,10 L120,10" />
          </svg>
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
          {#key right.id}
            <div class="art-bg" style={`background-image: url(${artSrc(right, 80)})`}></div>
            <img src={artSrc(right, ART_W)} alt={right.album} on:load={() => mark('cover:loaded', { side: 'right', id: right.id })} />
          {/key}
          <div class="meta">
            <div class="names"><strong>{right.title}</strong><span class="muted">{right.artist}</span></div>
          </div>
          <svg class="string" class:wave={playing === 'right' && !pausedNow} viewBox="0 0 120 20" preserveAspectRatio="none" aria-hidden="true">
            <path bind:this={rightPath} d="M0,10 L120,10" />
          </svg>
        {/if}
      </button>
    {/if}
  </main>

  {#if audioBlocked}
    <button class="btn primary unmute" on:click={startAudio}><Play size={18} /> Tap to start audio</button>
  {/if}

  {#if celebrating}
    <div class="celebrate">
      <div class="celebrate-inner">
        <span class="celebrate-icon"><Trophy size={48} /></span>
        <p class="celebrate-title">Toplist complete</p>
        <p class="muted">{matches} {matches === 1 ? 'match' : 'matches'} played</p>
      </div>
    </div>
  {/if}

  {#each [0, 1] as d}
    <audio
      bind:this={els[d][0]}
      preload="none"
      on:loadedmetadata={(e) => seekToStart(e, decks[d].left)}
      on:canplay={(e) => seekToStart(e, decks[d].left)}
      on:play={syncPaused}
      on:pause={syncPaused}
      on:ended={syncPaused}
    ></audio>
    <audio
      bind:this={els[d][1]}
      preload="none"
      on:loadedmetadata={(e) => seekToStart(e, decks[d].right)}
      on:canplay={(e) => seekToStart(e, decks[d].right)}
      on:play={syncPaused}
      on:pause={syncPaused}
      on:ended={syncPaused}
    ></audio>
  {/each}

  <footer>
    <!-- the action bar sits at the bottom: thumb reach on a phone -->
    <div class="controls">
      <button class="btn" on:click={togglePause} title="Pause or resume (space)" aria-label={pausedNow ? 'Play' : 'Pause'}>
        {#if pausedNow}<Play size={24} />{:else}<Pause size={24} />{/if}
      </button>
      <button class="btn" on:click={undo} title="Undo last match (U)" aria-label="Undo">
        <Undo2 size={24} />
      </button>
      <button class="btn" on:click={skip} title="Skip (S)" aria-label="Skip">
        <SkipForward size={24} />
      </button>
      <button class="btn" on:click={() => choose('tie')} title="Tie (T)" aria-label="Tie">
        <Equal size={24} />
      </button>
      <button class="btn help-btn" on:click={() => (showHelp = true)} title="Help" aria-label="Help">
        <CircleHelp size={24} />
      </button>
    </div>
    {#if err}<p class="error" role="alert">{err}</p>{/if}
  </footer>

  {#if showHelp}
    <div
      class="overlay"
      role="dialog"
      aria-modal="true"
      aria-label="Help"
      tabindex="-1"
      on:click|self={() => (showHelp = false)}
      on:keydown={(e) => e.key === 'Escape' && (showHelp = false)}
    >
      <div class="card helpcard">
        <h2>How it works</h2>
        <p>Tap a cover to play it. Tap again to pick it as the winner.</p>
        <p>The less-played songs come up more often. The list finishes when the top {list.top_n} stops changing.</p>
        <div class="helpkeys">
          <span><kbd>←</kbd><kbd>→</kbd> play side</span>
          <span><kbd>space</kbd> pause</span>
          <span><kbd>S</kbd> skip</span>
          <span><kbd>T</kbd> tie</span>
          <span><kbd>U</kbd> undo</span>
          <span><kbd>Esc</kbd> exit</span>
        </div>
        <button class="btn primary" on:click={() => (showHelp = false)}>Got it</button>
      </div>
    </div>
  {/if}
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
    gap: 8px;
    padding: 10px 16px;
    font-size: 14px;
  }
  .progress {
    height: 3px;
    background: var(--line);
    overflow: hidden;
  }
  .progress-bar {
    height: 100%;
    background: var(--accent);
    transition: width 0.4s ease;
  }
  header button {
    width: 44px;
    height: 44px;
    flex-shrink: 0;
    padding: 0;
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  .counter {
    flex: 1;
    min-width: 0;
    display: flex;
    align-items: baseline;
    gap: 14px;
    overflow: hidden;
    font-size: 14px;
  }
  .counter .name {
    color: var(--ink);
    font-family: var(--display);
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .counter > span {
    flex-shrink: 0;
    white-space: nowrap;
  }
  /* the action bar sits at the bottom, where a thumb reaches it */
  .controls {
    display: flex;
    gap: 8px;
    justify-content: center;
    padding: 4px 0 10px;
  }
  /* square icon targets: .btn padding would push the glyph off centre */
  .controls .btn {
    width: 52px;
    height: 52px;
    padding: 0;
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  main {
    flex: 1;
    display: flex;
    min-height: 0;
    /* fast fade in: the new pair should snap into place */
    transition: opacity 0.08s ease;
  }
  main.swapping {
    opacity: 0;
    /* slower fade out: a gentle exit for the previous pair */
    transition: opacity 0.2s ease;
  }
  .loading {
    flex: 1;
    display: flex;
    align-items: center;
    justify-content: center;
  }
  .spinner {
    width: 36px;
    height: 36px;
    border: 3px solid var(--line);
    border-top-color: var(--muted);
    border-radius: 50%;
    animation: spin 0.8s linear infinite;
  }
  @keyframes spin {
    to { transform: rotate(1turn); }
  }
  .unmute {
    position: fixed;
    top: 50%;
    left: 50%;
    transform: translate(-50%, -50%);
    z-index: 30;
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 16px;
    padding: 14px 24px;
    border-radius: 999px;
    box-shadow: 0 8px 30px rgba(0, 0, 0, 0.4);
  }
  .celebrate {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.85);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 40;
    animation: fadein 0.3s ease;
  }
  .celebrate-inner {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 12px;
    animation: pop 0.5s cubic-bezier(0.34, 1.56, 0.64, 1);
  }
  .celebrate-icon {
    display: inline-flex;
    color: var(--accent);
    animation: bounce 0.6s ease infinite alternate;
  }
  .celebrate-title {
    font-family: var(--display);
    font-size: 28px;
    font-weight: 700;
    margin: 0;
  }
  @keyframes fadein {
    from { opacity: 0; }
  }
  @keyframes pop {
    from { transform: scale(0.6); opacity: 0; }
  }
  @keyframes bounce {
    from { transform: translateY(0); }
    to { transform: translateY(-8px); }
  }
  .half {
    flex: 1;
    position: relative;
    overflow: hidden;
    background: var(--panel);
    transition:
      opacity 0.6s ease,
      filter 0.6s ease;
  }
  .half.dim {
    /* 0.55 keeps the dimmed title above 4.5:1 on its own cover */
    opacity: 0.55;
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
  /* blur-up backdrop: the 80px thumbnail scaled up and blurred fills the
     half instantly and stays behind the cover as ambient color. the cover
     itself uses contain so the full artwork is always visible — cover
     cropped square art to a narrow strip on phone screens. */
  .art-bg {
    position: absolute;
    inset: -40px;
    background-size: cover;
    background-position: center;
    filter: blur(50px) brightness(0.6) saturate(1.2);
    z-index: 0;
  }
  .half img {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    object-fit: contain;
    z-index: 1;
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
    z-index: 2;
  }
  .names {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  /* both lines ellipsize: a long artist must not be clipped by the half */
  .names strong,
  .names span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .names strong {
    font-size: clamp(13px, 3.6vw, 17px);
  }
  .names span {
    font-size: clamp(11px, 3vw, 14px);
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
    z-index: 2;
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
  .half.win img {
    animation: winglow 0.5s ease;
  }
  .half.win::after {
    content: '';
    position: absolute;
    inset: 0;
    border: 3px solid var(--accent);
    animation: winring 0.5s ease forwards;
    z-index: 3;
    pointer-events: none;
  }
  @keyframes winglow {
    0%, 100% { filter: brightness(1); }
    30% { filter: brightness(1.3); }
  }
  @keyframes winring {
    0% { opacity: 0.9; }
    100% { opacity: 0; }
  }
  footer {
    padding: 8px 16px 12px;
    text-align: center;
  }
  .error {
    margin: 0;
    font-size: 13px;
  }
  .help-btn {
    color: var(--muted);
  }
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.72);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 50;
    padding: 16px;
  }
  .helpcard {
    width: min(420px, 100%);
    display: flex;
    flex-direction: column;
    gap: 14px;
  }
  .helpcard h2 {
    margin: 0;
    font-size: 18px;
  }
  .helpcard p {
    margin: 0;
    font-size: 14px;
    line-height: 1.5;
    color: var(--muted);
  }
  .helpkeys {
    display: flex;
    flex-wrap: wrap;
    gap: 6px 16px;
    font-size: 13px;
    color: var(--muted);
  }
  kbd {
    font: 11px/1 ui-monospace, SFMono-Regular, Menlo, monospace;
    padding: 2px 5px;
    margin-right: 3px;
    border: 1px solid var(--line);
    border-bottom-width: 2px;
    border-radius: 4px;
    background: var(--panel-2);
  }
  audio {
    display: none;
  }
  /* no media query flips the split: a thumb reaches both sides left/right,
     and a vertical divide leaves the covers big enough */
  .half:first-child {
    border-right: 2px solid var(--bg);
  }
  @media (max-width: 640px) {
    .meta {
      padding: 32px 12px 12px;
    }
    .controls .btn {
      width: 46px;
      height: 46px;
    }
  }
</style>
