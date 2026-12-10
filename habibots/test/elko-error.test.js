/* Elko error replies fail the pending request immediately.

   When Elko can't dispatch/handle one of our messages it answers with
   {to:"error", op:"debug", msg:"error handling message: ..."} (Elko
   RoutingActor.debugMsg) instead of a type:"reply". Previously that was
   ignored, so the request sat out its 10 s reply timeout and then reset the
   session (the sagebot reconnect-every-~24-min symptom). Now the waiter is
   failed at once with err.elkoError, and the session is left alone; genuine
   silence still times out and resets as before.

   No network and no real 10 s waits: send() is stubbed (or the real ~500 ms
   pre-send delay is the only real time spent), and the silence path uses a
   short explicit timeout. */
'use strict'

const { test } = require('node:test')
const assert = require('node:assert')
const HabiBot = require('../habibot.js')
const { createSingleFlight } = require('../lib/sage/single-flight')
const awareness = require('../lib/sage/awareness')
const { executeAction } = require('../lib/sage/tools')
const { HabitatWorld } = require('../../habiworld')

const AVATAR_REF = 'user-testbot-1'

function notFound(ref) {
  return {
    to: 'error',
    op: 'debug',
    msg: 'error handling message: org.elkoserver.foundation.actor.MessageHandlerException: ' +
      `target object '${ref}' not found`,
  }
}

// HabiBot on a fake, already-"connected" socket (same shape as
// watchdog.test.js). With fastSend, send() skips the actionQueue's
// pre-send delay but still does the real 'ME' substitution.
function fakeBot(opts) {
  const bot = new HabiBot('127.0.0.1', 9, 'testbot')
  bot.config.shouldReconnect = false
  bot.connected = true
  bot.names.ME = AVATAR_REF
  let destroys = 0
  bot.server = {
    destroy: () => { destroys++; bot.connected = false },
    write: (data, enc, cb) => { if (typeof cb === 'function') cb() },
  }
  if (opts && opts.fastSend) {
    const fast = (msg) => {
      if (msg.to) msg.to = bot.substituteName(msg.to)
      return Promise.resolve()
    }
    bot.send = fast
    bot.sendWithDelay = fast
  }
  return { bot, destroys: () => destroys }
}

// Let the send's .then() run and arm the waiter.
const settle = () => new Promise((r) => setImmediate(r))
const tick = (ms) => new Promise((r) => setTimeout(r, ms))

async function waitFor(pred, ms) {
  const end = Date.now() + (ms || 3000)
  while (!pred()) {
    if (Date.now() > end) throw new Error('waitFor timed out')
    await tick(10)
  }
}

function assertNoPending(bot) {
  assert.equal(bot._pendingReply, null, '_pendingReply cleared')
  assert.equal(bot._pendingReplyOp, null, '_pendingReplyOp cleared')
  assert.equal(bot._pendingRequest, null, '_pendingRequest cleared')
}

// ── (a) immediate rejection ─────────────────────────────────────────

test('Elko error for the pending request rejects immediately, no reset', async () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  let resets = 0
  const realReset = bot.resetSession.bind(bot)
  bot.resetSession = (r) => { resets++; realReset(r) }

  const started = Date.now()
  const p = bot.sendForReply({ op: 'OPEN', to: 'item-door.1' }) // default 10 s timeout
  await settle()
  assert.equal(bot._pendingReplyOp, 'OPEN')
  bot.processElkoMessage(notFound('item-door.1'))

  const err = await p.then(() => null, (e) => e)
  assert.ok(err, 'rejected')
  assert.equal(err.elkoError, true)
  assert.equal(err.op, 'OPEN')
  assert.equal(err.to, 'item-door.1')
  assert.match(err.message, /OPEN/)
  assert.match(err.message, /target object 'item-door\.1' not found/)
  assert.ok(Date.now() - started < 1000, 'failed fast, not after the 10 s timeout')
  assert.equal(resets, 0, 'resetSession not called')
  assert.equal(destroys(), 0, 'socket left alone')
  assert.equal(bot.connected, true)
  assertNoPending(bot)
})

test('ME is matched by its substituted avatar ref', async () => {
  const { bot } = fakeBot({ fastSend: true })
  const p = bot.sendForReply({ op: 'WALK', to: 'ME', x: 1, y: 2, how: 0 })
  await settle()
  bot.processElkoMessage(notFound(AVATAR_REF))
  const err = await p.then(() => null, (e) => e)
  assert.equal(err && err.elkoError, true)
  assert.equal(err.to, AVATAR_REF)
})

test('an Elko error with no target ref is attributed to the pending request', async () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  const p = bot.sendForReply({ op: 'GET', to: 'item-x' })
  await settle()
  bot.processElkoMessage({ to: 'error', op: 'debug', msg: 'error handling message: java.lang.NullPointerException' })
  const err = await p.then(() => null, (e) => e)
  assert.equal(err && err.elkoError, true)
  assert.match(err.message, /NullPointerException/)
  assert.equal(destroys(), 0)
  assertNoPending(bot)
})

test('the error does not reach the world model or op callbacks', async () => {
  const { bot } = fakeBot({ fastSend: true })
  let applied = 0
  const realApply = bot.world.apply.bind(bot.world)
  bot.world.apply = (o) => { applied++; return realApply(o) }
  let debugCallbacks = 0
  bot.on('debug', () => { debugCallbacks++ })
  bot.processElkoMessage(notFound('item-x'))
  assert.equal(applied, 0)
  assert.equal(debugCallbacks, 0)
})

// ── (b) genuine silence still times out and resets ──────────────────

test('genuine silence still times out and resets the session', async () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  const err = await bot.sendForReply({ op: 'GET', to: 'item-x' }, 50).then(() => null, (e) => e)
  assert.match(err.message, /timed out .* waiting for reply/)
  assert.notEqual(err.elkoError, true)
  assert.equal(destroys(), 1, 'the stuck reply dropped the socket')
  assert.equal(bot._resetHistory[0].reason, 'reply:GET')
  assertNoPending(bot)
})

// ── (c) unsolicited / mismatched / late errors ──────────────────────

test('an unsolicited Elko error with nothing pending is logged and dropped', () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  assert.doesNotThrow(() => bot.processElkoMessage(notFound('item-gone')))
  assert.doesNotThrow(() => bot.processElkoMessage({ to: 'error', op: 'debug' })) // no msg at all
  assert.equal(destroys(), 0)
  assertNoPending(bot)
})

test('an error naming a different target is not assigned to the pending request', async () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  const p = bot.sendForReply({ op: 'GET', to: 'item-mine' }, 5000)
  await settle()
  // e.g. the late error for an earlier fire-and-forget send
  bot.processElkoMessage(notFound('item-someone-else'))
  assert.equal(bot._pendingReplyOp, 'GET', 'still waiting')
  bot.processElkoMessage({ type: 'reply', ok: true })
  const reply = await p
  assert.equal(reply.ok, true, 'the real reply still resolves it')
  assert.equal(destroys(), 0)
  assertNoPending(bot)
})

test('an error arriving after the request already timed out is dropped', async () => {
  const { bot } = fakeBot({ fastSend: true })
  const err = await bot.sendForReply({ op: 'GET', to: 'item-x' }, 20).then(() => null, (e) => e)
  assert.match(err.message, /timed out/)
  assert.doesNotThrow(() => bot.processElkoMessage(notFound('item-x')))
  assertNoPending(bot)
})

// ── region transit (newRegion) ──────────────────────────────────────

test('an Elko error during a region transit fails newRegion immediately, no reset', async () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  const p = bot.newRegion(2) // default 15 s arrival timeout
  await settle()
  assert.ok(bot._pendingTransit, 'transit armed after the NEWREGION write')
  bot.processElkoMessage(notFound(AVATAR_REF))
  const err = await p.then(() => null, (e) => e)
  assert.equal(err && err.elkoError, true)
  assert.equal(err.op, 'NEWREGION')
  assert.equal(destroys(), 0)
  assert.equal(bot._pendingTransit, null)
  assert.equal((bot.callbacks.enteredRegion || []).length, 0, 'arrival listener removed')
})

test('a completed transit disarms itself (a later error is not mis-assigned)', async () => {
  const { bot } = fakeBot({ fastSend: true })
  const p = bot.newRegion(0, 5000)
  await settle()
  bot.callbacks.enteredRegion.forEach((cb) => cb(bot, { to: 'context-elsewhere' }))
  await p
  assert.equal(bot._pendingTransit, null)
  assert.doesNotThrow(() => bot.processElkoMessage(notFound(AVATAR_REF)))
})

test('the silent-transit watchdog is unchanged: no arrival → reset + reject', async () => {
  const { bot, destroys } = fakeBot({ fastSend: true })
  const err = await bot.newRegion(0, 50).then(() => null, (e) => e)
  assert.match(err.message, /timed out .* waiting for enteredRegion/)
  assert.equal(destroys(), 1)
  assert.equal(bot._pendingTransit, null)
})

// ── (d) sage: single-flight + in-region re-check ────────────────────

test('sage tick guard: wander and interact cannot overlap', async () => {
  const skipped = []
  const guard = createSingleFlight((name, holder) => skipped.push([name, holder]))
  let release
  const order = []
  const wander = guard.run('wanderTick', async () => {
    order.push('wander:start')
    await new Promise((r) => { release = r })
    order.push('wander:end')
  })
  assert.equal(guard.busy, true)
  let interactRan = false
  await guard.run('interactTick', async () => { interactRan = true })
  assert.equal(interactRan, false, 'interact skipped while wander holds the guard')
  assert.deepEqual(skipped, [['interactTick', 'wanderTick']])
  release()
  await wander
  assert.equal(guard.busy, false)
  await guard.run('interactTick', async () => { interactRan = true })
  assert.equal(interactRan, true, 'runs once the guard is free')
  assert.deepEqual(order, ['wander:start', 'wander:end'])
})

test('sage tick guard is released even when the tick throws', async () => {
  const guard = createSingleFlight()
  const res = await guard.run('interactTick', async () => { throw new Error('boom') })
  assert.equal(res, undefined, 'never rejects')
  assert.equal(guard.busy, false)
})

function sceneBot() {
  const bot = {
    config: { username: 'Sage' }, names: {}, noids: {}, avatars: {}, history: {},
    orientation: 0, world: new HabitatWorld(),
  }
  // Same wire shape as awareness.test.js's scene().
  const make = (to, ref, name, mod, you) => bot.world.apply({
    op: 'make', to, you: !!you, obj: { type: 'item', ref, name, mods: [mod] } })
  make('session', 'context-plaza', 'The Plaza',
    { type: 'Region', orientation: 0, neighbors: ['', '', '', ''] })
  make('context-plaza', 'user-sage-1', 'Sage', { type: 'Avatar', noid: 10, x: 20, y: 140 }, true)
  make('context-plaza', 'user-pat-1', 'Pat', { type: 'Avatar', noid: 30, x: 80, y: 140 })
  make('context-plaza', 'item-book-1', 'a book', { type: 'Book', noid: 40, x: 60, y: 140 })
  return bot
}

test('in-region re-check: a gone object (or a left region) is skipped', () => {
  const bot = sceneBot()
  assert.equal(awareness.stillDirectlyInRegion(bot, 'item-book-1'), true)
  // Someone else picks the book up after sage chose it → no longer a target.
  bot.world.apply({ op: 'GET$', noid: 30, target: 40, how: 0 })
  assert.equal(awareness.stillDirectlyInRegion(bot, 'item-book-1'), false)
  // Region left entirely (changeContext clears the world).
  const bot2 = sceneBot()
  bot2.world.apply({ type: 'changeContext', context: 'context-elsewhere' })
  assert.equal(awareness.stillDirectlyInRegion(bot2, 'item-book-1'), false)
  assert.equal(awareness.stillDirectlyInRegion(bot2, ''), false)
  assert.equal(awareness.stillDirectlyInRegion({}, 'item-door-1'), false)
})

// ── (e) caller level ────────────────────────────────────────────────

test('caller: sage walk_to_exit tool gets {ok:false} on an Elko error; session and state stay clean', async () => {
  // Real HabiBot walkToExit → walkTo → newRegion, through sage's executeAction
  // (the same path the LLM tools and wanderTick use).
  const { bot, destroys } = fakeBot()
  bot.neighbors = ['context-n', 'context-e', 'context-s', 'context-w']
  const guard = createSingleFlight()
  let result
  const run = guard.run('wanderTick', async () => {
    result = await executeAction({ name: 'walk_to_exit', input: { direction: 'UP' } }, bot, {})
  })
  await waitFor(() => bot._pendingTransit) // WALK + NEWREGION written (real pre-send delays)
  assert.equal(guard.busy, true, 'guard held across the transit')
  bot.processElkoMessage(notFound(AVATAR_REF))
  await run
  assert.equal(result.ok, false)
  assert.match(result.error, /Elko error/)
  assert.equal(guard.busy, false, 'guard released')
  assert.equal(destroys(), 0, 'no session reset')
  assert.equal(bot.connected, true)
  assert.equal(bot._pendingTransit, null)
  assertNoPending(bot)

  // And the bot keeps working: the next request round-trips normally.
  const p = bot.sendForReply({ op: 'GET', to: 'item-x' }, 5000)
  await waitFor(() => bot._pendingReplyOp === 'GET')
  bot.processElkoMessage({ type: 'reply', ok: true })
  assert.equal((await p).ok, true)
})
