// E2E: match transition performance and bandwidth measurement.
//
// Run from the toplist app directory:
//   ./e2e/run.sh
//
// Requires: Go server on :8080, vite on :5173 (run.sh starts both),
// playwright + chromium (npm i -D playwright && npx playwright install chromium).
//
// The test logs in, opens the first list with songs, enters the match
// screen, picks a winner, and reports:
//   - timing marks from debug.js (enable with ?debug=1 or localStorage)
//   - per-request network sizes via CDP
//   - cover load timing relative to the swap mark (ghosting detection)

import { chromium } from 'playwright'
import { fileURLToPath } from 'url'
import { dirname, join } from 'path'

const HERE = dirname(fileURLToPath(import.meta.url))
const OUT = join(HERE, 'shots')
const BASE = process.env.TOP_LIST_BASE || 'http://localhost:5173'

import { mkdirSync } from 'fs'
mkdirSync(OUT, { recursive: true })

const browser = await chromium.launch()
const page = await browser.newPage({ viewport: { width: 1280, height: 800 } })

// Enable debug marks in the app
await page.addInitScript(() => localStorage.getItem('toplist_debug') !== '1' && localStorage.setItem('toplist_debug', '1'))

// Track network via CDP — streaming audio never fires 'response' body
const requests = []
const client = await page.context().newCDPSession(page)
await client.send('Network.enable')
client.on('Network.requestWillBeSent', (e) => {
  if (!e.request.url.includes('/api/')) return
  requests.push({ url: e.request.url.replace(/^.*\/api/, '/api'), type: e.type, size: 0, done: false })
})
client.on('Network.loadingFinished', () => {
  const r = requests.find((r) => !r.done)
  if (r) r.done = true
})
client.on('Network.dataReceived', (e) => {
  const r = requests.find((r) => !r.done)
  if (r) r.size += e.dataLength
})

// Collect debug marks from console
const marks = []
page.on('console', (msg) => {
  const text = msg.text()
  if (text.includes('[toplist:')) marks.push(text)
})

// --- login ---
await page.goto(BASE)
await page.waitForLoadState('networkidle')
const tokenInput = page.locator('#token')
if (await tokenInput.count()) {
  await page.fill('#token', process.env.TOP_LIST_TOKEN || 'dev')
  await page.click('button[type=submit]')
  await page.waitForLoadState('networkidle')
}

// --- open first list that has songs ---
const listButtons = page.locator('.list .open')
const count = await listButtons.count()
let opened = false
for (let i = 0; i < count; i++) {
  const text = await listButtons.nth(i).textContent()
  if (text.includes('songs') && !text.includes('0 songs')) {
    await listButtons.nth(i).click()
    opened = true
    break
  }
}
if (!opened) {
  console.error('No list with songs found. Seed data or pull a pool first.')
  process.exit(1)
}
await page.waitForLoadState('networkidle')
await page.waitForTimeout(1000)

// --- enter match screen ---
const rankBtn = page.locator('button:has-text("Continue ranking"), button:has-text("Start ranking")').first()
if (!(await rankBtn.count())) {
  console.error('No ranking button found. List may be done or pool too small.')
  process.exit(1)
}
await rankBtn.click()
await page.waitForTimeout(3000)

// --- measured transition ---
marks.length = 0
requests.length = 0

const beforeTitles = await page.locator('.half .names strong').allTextContents()
console.log('Before:', beforeTitles.join(' vs '))

const leftHalf = page.locator('.half').first()
const clickTime = Date.now()
await leftHalf.click()
// first click may just start playback; click again if titles haven't changed
if (await page.locator('.celebrate').count() === 0) {
  await page.waitForTimeout(200)
  const stillSame = await page.locator('.half .names strong').allTextContents()
  if (JSON.stringify(stillSame) === JSON.stringify(beforeTitles)) {
    await leftHalf.click()
  }
}

await page.screenshot({ path: join(OUT, 'transition-start.png') })
await page.waitForTimeout(1500)
await page.screenshot({ path: join(OUT, 'transition-end.png') })

const afterTitles = await page.locator('.half .names strong').allTextContents()
console.log('After: ', afterTitles.join(' vs '))
console.log(`Wall time: ${Date.now() - clickTime}ms`)

// --- report: marks ---
console.log('\n=== MARKS ===')
for (const m of marks) console.log(m)

// --- report: network ---
console.log('\n=== NETWORK ===')
let total = 0
const byType = {}
for (const r of requests) {
  total += r.size
  const type = r.url.includes('/art/') ? 'art' : r.url.includes('/audio/') ? 'audio' : 'api'
  byType[type] = (byType[type] || 0) + r.size
  console.log(`${r.type} ${(r.size / 1024).toFixed(1)}KB ${r.done ? 'done' : 'streaming'} ${r.url}`)
}
console.log(`\nTotal: ${(total / 1024).toFixed(1)}KB`)
console.log(`  Art:   ${((byType.art || 0) / 1024).toFixed(1)}KB`)
console.log(`  Audio: ${((byType.audio || 0) / 1024).toFixed(1)}KB`)
console.log(`  API:   ${((byType.api || 0) / 1024).toFixed(1)}KB`)

// --- report: timing analysis ---
console.log('\n=== TIMING ===')
const markMap = {}
for (const m of marks) {
  const match = m.match(/\[toplist:([\w:]+)\]\s+([\d.]+)ms/)
  if (match) markMap[match[1]] = parseFloat(match[2])
}
const delta = (a, b) => markMap[a] && markMap[b] ? `${(markMap[b] - markMap[a]).toFixed(0)}ms` : 'n/a'
console.log(`  POST:          ${delta('choose:start', 'choose:post-done')}`)
console.log(`  src set:       ${delta('pair:start', 'pair:src-set')}`)
console.log(`  fade out:      ${delta('pair:fade-out-start', 'pair:swap')}`)
console.log(`  swap->audio:   ${delta('pair:swap', 'pair:audio-playing')}`)
console.log(`  swap->cover:   ${delta('pair:swap', 'cover:loaded')}`)
console.log(`  choose total:  ${delta('choose:start', 'choose:done')}`)

await browser.close()
console.log('\nScreenshots in', OUT)
