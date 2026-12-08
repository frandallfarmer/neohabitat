// Phase 2–5 harness: connect to the live server, enter a context, and render the region
// from habiworld's make-storm — the real C64-model path:
//
//   websocketProxy ──▶ Transport ──▶ habiworld.apply (state + host behaviors) ──▶ regionView
//                                    └─▶ ctx.sound / dispatch (command + reply + neighbor)
//
// No habibot anywhere. habiworld owns all state; this file only moves messages in and
// projects state out for rendering. Avatar walks/gestures are replayed client-side on the
// render cadence (see lib/avatar-chore.js).

import { h, render } from "preact"
import htm from "htm"
import { useEffect } from "preact/hooks"
import { signal } from "@preact/signals"
import { Transport } from "./transport.js"
import { loadHabiworld } from "./habiworld.js"
import { worldToObjects } from "./world-adapter.js"
import { createAvatarMotion } from "./avatar-chore.js"
import { getSoundEngine, installFocusResume, SOUND_TRACE } from "./sound.js"
import { buildPresentationClient } from "./presentation.js"
import { buildDispatchClient } from "./world-client.js"
import {
  BalloonStage,
  createBalloonState,
  clearBalloonState,
  pushBalloon,
  trackAvatarsForBalloons,
} from "./balloons.js"
import {
  TextInputLine,
  createTextInputState,
  applyEspReply,
  clearTextLine,
  setPromptLine,
  endPrompt,
} from "./text-input.js"
import { Scale } from "../habirender/render.js"
import { dispatchVerb } from "./verb-dispatch.js"
import { actionFromCommand, CURSOR_NORMAL, CURSOR_GO, CURSOR_STOP } from "./cursor.mjs"
import { BusyState, shouldPace, paceCount, minWaitMs, SETTLE_GAP_MS } from "./busy.mjs"
import { modeState, MODE_REGION, MODE_INVENTORY, MODE_TEXT, MODE_CUSTOMIZE, resolveMode, pickFromContainerUI } from "./modes.js"
import { InventoryView } from "./inventory-view.js"
import { CustomizeView } from "./customize-view.js"
import { OnScreenKeyboard } from "./onscreen-keyboard.mjs"
import { TextView } from "./text-view.js"
import { TitleScreen } from "./title.js"

const RENDER_BASE = "./habirender/"
const _fetch = globalThis.fetch.bind(globalThis)
globalThis.fetch = (input, init) => {
  if (typeof input === "string" && !/^([a-z][a-z0-9+.-]*:|\/|\.\/|\.\.\/)/i.test(input)) input = RENDER_BASE + input
  return _fetch(input, init)
}

const html = htm.bind(h)
// action_head.i — avatar class sound slots used by avatar_talk.m / generic_broadcast.m
const ESP_ACTIVATES = 6
const ESP_MESSAGE_SENT = 7
const ESP_MESSAGE_RECEIVED = 8
const ESP_DEACTIVATES = 9
const q = (k, d) => new URLSearchParams(location.search).get(k) ?? d
// The game socket reaches the websocketProxy (a byte-pipe to bridge:1986). Over plain HTTP
// (dev/local) we hit it directly at the page host on its fixed port (pushserver listenAddr
// 0.0.0.0:1987). Over HTTPS that would be mixed-content (wss required), and exposing a second TLS
// port is avoidable: the prod Caddy front terminates TLS on 443 and reverse-proxies
// wss://<host>/ws → ws://…:1987, so use the page's own origin + the /ws path (no explicit port).
// A ?ws= param overrides either way.
const WS_PROXY_PORT = 1987
const wsDefault = () => {
  const base = q("ws", location.protocol === "https:"
    ? `wss://${location.host}/ws`
    : `ws://${location.hostname}:${WS_PROXY_PORT}`)
  // Forward the docent-session id (set on the /neohabitat iframe URL) onto the WS so the proxy can
  // correlate this login with the docent page. It can't ride as a cookie: the docent page is HTTP
  // :80 while the wss:// socket is HTTPS :443 (Caddy), and schemeful SameSite drops the cookie
  // across that http→https hop. The explicit param is scheme-agnostic (the SSE uses one too).
  const docent = q("docent", null)
  return docent ? `${base}${base.includes("?") ? "&" : "?"}docent=${encodeURIComponent(docent)}` : base
}
const qNum = (k, d) => {
  const v = Number(q(k, d))
  return Number.isFinite(v) && v > 0 ? v : d
}

// The renderer-agnostic client shell. `adapter` supplies the region renderer + the coordinate-bound
// hooks (RegionView, Cursor, pickRegionTarget, edgeCoord, sideChevronStyle, onRegionReset,
// installFit); everything else here is shared UI/wiring and is the source of truth for both the 2D
// and 3D clients. Returns the App component. See lib/render2d-adapter.js / render3d-adapter.js.
export async function createClientShell(adapter) {
  if (SOUND_TRACE) {
    console.log("[sound-trace] enabled — filter console on 'sound-trace'; remove via SOUND_TRACE=false in lib/sound.js")
  }
  const { errors } = await import("../habirender/view.js")
  const { HabitatWorld, classes, dispatch, performGesture, performFnKey, constants } = await loadHabiworld()
  const {
    ACTION_DO,
    ACTION_RDO,
    ACTION_GO,
    ACTION_GET,
    ACTION_PUT,
    ACTION_TALK,
  } = constants

  const world = new HabitatWorld()
  const avatarMotion = createAvatarMotion()
  const pickState = { layoutMap: null, objects: null }
  let hs = null
  let dispatchClient = null
  // The habiworld presentation client (sound/chore/balloon hooks). Held at this scope because
  // world.clear() (fired on every changeContext) nulls world._client, so it must be re-registered
  // after a region transition — see resetForRegion.
  let presentation = null
  // Busy/wait interlock — Main/cursor.m command_selected / flashing. One command at a time:
  // while busy the cursor freezes + blinks and EVERY other action is refused (keyboard.m bails
  // on command_selected), until the reply, the avatar animation, and any make-storm it triggered
  // have all settled, then a base throttle. Plus co-presence catch-up holds so slow native C64s
  // stay in lockstep (see lib/busy.mjs). `busy` is the signal the cursor reads.
  const busyState = new BusyState()
  const busy = signal(false)
  // The cursor icon to blink while busy (the selected command: GO for an edge walk, the picked
  // verb for a pie command, STOP otherwise). Set by withBusy at arm time; the cursor reads it.
  const busyIcon = signal(CURSOR_STOP)
  // Warp the game cursor to a canvas-px point (e.g. an edge chevron's clamped destination) so the
  // GO blink renders where the walk is headed instead of wherever the pointer last sat. { x, y }
  // in unscaled region-canvas px; the cursor scales it. A new object each set so the cursor reacts.
  const cursorWarp = signal(null)
  let busyTimer = null
  const nowMs = () => Date.now()
  // Recompute the signal from busyState and (re)schedule the flip-off timer at the deadline.
  const refreshBusy = () => {
    const b = busyState.isBusy(nowMs())
    if (busy.value !== b) busy.value = b
    if (busyTimer) { clearTimeout(busyTimer); busyTimer = null }
    const ms = busyState.msUntilIdle(nowMs())
    if (b && ms > 0) busyTimer = setTimeout(refreshBusy, ms + 16)
  }
  // Resolve once my command's make-storm has gone quiet (or never came): the contents makes for
  // e.g. a container OPEN arrive on the wire around the reply; give them a grace window to start,
  // then wait for the burst to settle. applyInbound's noteMake() feeds the burst.
  const waitStormSettle = (startedAt) => new Promise((resolve) => {
    const tick = () => {
      const t = nowMs()
      if (busyState.sawMakeThisCommand) { if (busyState.stormSettled(t)) return resolve() }
      else if (t - startedAt >= SETTLE_GAP_MS) return resolve()
      setTimeout(tick, 60)
    }
    tick()
  })
  // Run a user command under the interlock: arm (freeze + blink), do it, then hold through the
  // animation tail (whenIdle — the animation_wait_bit analog), the make-storm settle, and the
  // base throttle before releasing. Bots/textclient will get this for free once busy.mjs lifts
  // into habiworld (deferred); for now it's the webclient's own lockout.
  // NOTE: deliberately NO safety timeout here. If a behavior awaits something that never
  // resolves (e.g. awaiting a reply the server never sends), the cursor blinks forever — and
  // that loud, obvious hang IS the bug report. A cap would mask such bugs as subtle intermittent
  // locks. Fix the root cause in the behavior instead (see generic_askOracle / ASK).
  const withBusy = async (fn, icon = CURSOR_STOP) => {
    if (busy.value) return undefined
    busyIcon.value = icon
    busyState.armCommand(nowMs())
    refreshBusy()
    try {
      const out = await fn()
      if (world.me?.noid != null) await avatarMotion.whenIdle?.(world.me.noid)
      await waitStormSettle(nowMs())
      return out
    } catch (e) {
      console.warn("[live] command failed:", e)
    } finally {
      // Per-command minimum wait, scaled by room population (BASE_WAIT_MS + PER_AVATAR_MS per
      // additional avatar) — measured from arm, so it only holds a command whose own work
      // finished faster than a C64's turn rate would. paceCount applies the ghost-as-#2 rule.
      busyState.releaseCommand(nowMs(), minWaitMs(paceCount(world)))
      refreshBusy()
    }
  }

  // keyboard.m que_gesture → do_a_gesture.m: Ctrl+1..0 trigger avatar gestures (the value
  // is the AV_ACT the host expects in POSTURE). Only while standing in the region — text /
  // inventory modes own the keyboard. Ctrl+digit isn't a typing key, so it never collides
  // with the speak line.
  const GESTURE_KEYS = {
    "1": 141, "2": 136, "3": 148, "4": 139, "5": 146, // wave point gimme jump stand_front
    "6": 143, "7": 134, "8": 135, "9": 140, "0": 142, // stand_back bend_over bend_back punch frown
  }
  window.addEventListener("keydown", (e) => {
    if (!e.ctrlKey || e.altKey || e.metaKey || e.shiftKey) return
    const gesture = GESTURE_KEYS[e.key]
    if (gesture === undefined) return
    if (modeState.value.mode !== MODE_REGION || !dispatchClient || !world.me || busy.value) return
    e.preventDefault()
    e.stopImmediatePropagation() // own Ctrl+digit — keep it out of the speak line
    withBusy(() => performGesture(world, gesture, dispatchClient)) // gestures flash the cursor too
  }, true) // capture: intercept before the text-input keydown handler runs

  // keyboard.m que_gesture → Region action slots 9–16: the F-keys. beta.mud's Region table
  // (C64 ground truth) drives which behavior each fires; we wire the host-backed subset.
  // F1 ghost is Phase 6c; F2 walking-music / F6 color are local-only client features.
  const FKEY_SLOT = { F1: 9, F2: 10, F3: 11, F4: 12, F5: 13, F6: 14, F7: 15, F8: 16 }
  // The cursor's last canvas position, so an F-key picks whatever the cursor is over
  // (que_gesture → update_cursor → pointed_noid). Only F7 ask_for_help needs the target.
  let lastCursor = null
  // Whether the pointer is currently over the region render area. The soft keyboard (and the
  // F-keys / RETURN it synthesizes) live OUTSIDE it, so the live under-cursor pick is stale there.
  let cursorInBounds = false
  // The off-region keyboard-command target. When the cursor is OUT of bounds (e.g. driving the
  // soft keyboard) keyboard commands target THIS, so RETURN (talk) and F7 still hit the fountain /
  // teleport you were just on. It DEFAULTS TO THE REGION (a plain broadcast / region-help target)
  // and only points at a specific object after you tap/verb one — and it REVERTS TO THE REGION
  // when you change regions or that object is deleted/destroyed, so a stale target never silently
  // swallows your talk or F-key. { noid, canvasX, canvasY, scale } for an object; REGION_TARGET else.
  const REGION_TARGET = { region: true }
  let lastTarget = REGION_TARGET
  // Resolve the target for a keyboard-driven command (F7, RETURN-talk): under the cursor while it
  // is in the region (the C64 pointed_noid); otherwise the last in-region target. REGION_TARGET (and
  // an empty under-cursor) resolves to null — i.e. the region / broadcast.
  const keyboardTargetPick = () => {
    const at = cursorInBounds ? lastCursor : lastTarget
    if (!at || at.region) return null
    const pick = adapter.pickRegionTarget(pickState, at.canvasX, at.canvasY, at.scale)
    if (pick?.noid != null && cursorInBounds) lastTarget = { noid: pick.noid, canvasX: at.canvasX, canvasY: at.canvasY, scale: at.scale }
    return pick
  }
  // Revert the off-region target to the region when the object it points at leaves the world
  // (deleted / destroyed / departed) — _deleteByNoid emits 'removed'. Otherwise a stale noid would
  // keep swallowing soft-kb talk/F-keys after the object is gone.
  world.on("removed", (rec) => {
    if (rec && rec.noid != null && lastTarget && lastTarget.noid === rec.noid) lastTarget = REGION_TARGET
  })
  window.addEventListener("keydown", (e) => {
    if (e.ctrlKey || e.altKey || e.metaKey || e.shiftKey) return
    const slot = FKEY_SLOT[e.key]
    if (slot === undefined) return
    if (modeState.value.mode !== MODE_REGION || !dispatchClient || !world.me || busy.value) return
    e.preventDefault() // suppress browser F-key defaults (F5 reload, F3 find, …)
    e.stopImmediatePropagation()
    let pointedNoid = null
    if (slot === 15) { // F7 ask_for_help points at the cursor object (or the last target if off-region)
      pointedNoid = keyboardTargetPick()?.noid ?? null
    }
    withBusy(() => performFnKey(world, slot, pointedNoid, dispatchClient))
  }, true)

  const objects = signal([])
  const status = signal({ kind: "", text: "ready — set parameters and Connect" })
  // MODE_CUSTOMIZE params (the worn Avatar + head noids + the eight selectable head styles),
  // set when the Hatchery flow begins. The eight styles come from the host's customization
  // vector (bridge hatchery.go NewHatcheryCustomizationVector); the canonical pre-randomized
  // set is the fallback for the manual entry hook below.
  const HATCHERY_HEAD_STYLES = [1, 2, 3, 4, 11, 21, 9, 30]
  const customizeParams = signal(null)
  const playEspSound = (idx) => {
    const noid = world.me?.noid
    if (noid == null) return
    world._client?.sound?.(idx, noid)
  }
  const balloonState = signal(createBalloonState({
    maxDisplayLines: qNum("balloonLines", 7),
    maxBalloonLines: qNum("balloonHeight", 4),
  }))
  const textInputState = signal(createTextInputState())
  // Client-initiated text prompt (ctx.requestTextInput — e.g. the ATM/token amount selector). It
  // reuses the text-input line in prompt mode (setPromptLine locks the prefix). onTextSubmit
  // resolves this with the typed value (sans the prefix) when set; resetForRegion abandons it.
  let pendingPromptResolve = null
  const requestTextInputUI = (prompt) =>
    new Promise((resolve) => {
      if (pendingPromptResolve) { const prev = pendingPromptResolve; pendingPromptResolve = null; prev(null) }
      pendingPromptResolve = resolve
      setPromptLine(textInputState.value, String(prompt ?? ""))
      textInputState.value = { ...textInputState.value }
    })
  // Optional on-screen keyboard — default ON for mobile browsers / touch devices (no physical
  // keyboard), OFF on desktop. `?osk=1`/`0` forces it. Never required; the toggle flips it.
  // The UA regex catches phones; coarse-pointer catches tablets / touch screens (incl. iPadOS,
  // which reports a desktop UA but a coarse primary pointer).
  const isMobile = /Mobi|Android|iPhone|iPad|iPod/i.test(navigator.userAgent || "")
    || (typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches)
  const showKeyboard = signal(q("osk", null) != null ? q("osk") === "1" : isMobile)
  const balloons = {
    push(w, text, meta) {
      const state = balloonState.value
      const espReceive = state.espPending && !String(text ?? "").startsWith("ESP from ")
      const shown = pushBalloon(state, w, text, meta)
      if (shown && espReceive) playEspSound(ESP_MESSAGE_RECEIVED)
      balloonState.value = { ...state }
    },
  }
  // Hatchery customizer instruction panel — drawn as the Avatar's own Habitat word
  // balloons (custom.m draw_balloon_quip over object #1), not a CSS chat box. Clears
  // the previous panel's lines, then pushes this panel's entries from world.me, each
  // in its C64 color ({ text, color }: yellow text, the prompt color, black spacers).
  const showHatcheryPanel = (entries) => {
    const state = balloonState.value
    state.lines = []
    state.quip = null
    const speaker = world.me?.noid ?? null
    for (const e of entries) pushBalloon(state, world, e.text, { speaker, vicColor: e.color })
    balloonState.value = { ...state }
  }
  let untrackBalloons = null
  const refresh = () => { objects.value = worldToObjects(world) }
  for (const ev of ["added", "removed", "regionDescribed", "regionChanged",
                    "moved", "stateChanged", "fieldChanged", "containerChanged", "lighting"]) {
    world.on(ev, refresh)
  }
  let transport = null
  let speakReplyPending = false
  let speakReplyTimer = null
  // ESP-mode toggles ride back on the reply; transport fires onReply for every reply (even
  // ones a dispatch consumed via sendForReply), so arming this before the send is enough.
  const armSpeakReply = () => {
    speakReplyPending = true
    if (speakReplyTimer) clearTimeout(speakReplyTimer)
    speakReplyTimer = setTimeout(() => { speakReplyPending = false }, 5000)
  }
  // C64 wait_for_region (comm_control.m): on every region transit the firmware purges ALL
  // region-local state (kill_quip, sprites_off, clear_text_line, command_selected=0xff,
  // purge_contents, clear_cache) before the new make storm renders. habiworld already cleared
  // its object table (changeContext → world.clear), and regionView fully unmounts while objects
  // is empty (so RegionCursor park/hold + the live pickState reset on remount). This tears down
  // the presentation-side state that outlives that unmount, so a long session of region hops
  // can't leak memory or leak stale state from the previous region.
  const resetForRegion = () => {
    // world.clear() (already run for this changeContext) nulled world._client — re-register the
    // presentation client so the new region's behavior-driven sound/chore/balloon hooks fire.
    // Without this, speech in the new region never produces a balloon (the panel only renders
    // with content, so it also looks like the whole balloon frame vanished).
    if (presentation) {
      if (typeof world.setClient === "function") world.setClient(presentation)
      else world._client = presentation
    }
    avatarMotion.clear()                                 // sprites_off + per-avatar animation
    adapter.onRegionReset?.()                            // clear_cache: drop decoded region art (2D trap cache)
    // Word balloons are persistent UI chrome, not a per-region chatroom — keep the scrollback
    // across the transition (it "does not go away"). Only the transient quip (the bubble pinned
    // over a now-departed speaker) and the half-open ESP header are region-specific; clear those.
    balloonState.value.quip = null
    balloonState.value.espPending = null
    balloonState.value.espAt = 0
    balloonState.value.revision++
    balloonState.value = { ...balloonState.value }
    if (untrackBalloons) untrackBalloons()               // re-seat balloon talker slots for the new region's avatars
    untrackBalloons = trackAvatarsForBalloons(balloonState.value, world)
    clearTextLine(textInputState.value)                  // clear_text_line: drop any half-typed line
    textInputState.value = { ...textInputState.value }
    pickState.layoutMap = null                           // stale region geometry (rebuilt on remount)
    pickState.objects = null
    lastCursor = null
    lastTarget = REGION_TARGET; cursorInBounds = false   // new region → talk/F-keys default to the region
    busyState.reset(); refreshBusy()                     // command_selected = 0xff: cancel any pending verb
    speakReplyPending = false
    if (speakReplyTimer) { clearTimeout(speakReplyTimer); speakReplyTimer = null }
    if (modeState.value.mode !== MODE_REGION) resolveMode(null) // close any open paper/book/inventory modal
    if (pendingPromptResolve) { const r = pendingPromptResolve; pendingPromptResolve = null; r(null) } // abandon any open ctx.requestTextInput
  }
  world.on("regionChanged", resetForRegion)
  const onTextSubmit = async (payload) => {
    if (!transport || !payload) return
    // C64 talk:: / ESP_talk:: send MESSAGE_speak to actor_noid; JSON uses the avatar ref.
    const avatarRef = world.me?.ref
    if (!avatarRef) {
      console.warn("[live] text submit: avatar not in region yet")
      return
    }
    if (payload.kind === "prompt") {
      if (pendingPromptResolve) {
        // Client-initiated prompt (ctx.requestTextInput): resolve the behavior locally with the
        // typed value — the line minus the locked prompt prefix (leftBound) — and leave prompt
        // mode. No server PROMPT_REPLY. An empty value lets the behavior abort (C64: zero = abort).
        const lb = textInputState.value.leftBound
        const typed = payload.text.slice(typeof lb === "number" && lb >= 0 ? lb : 0)
        const resolve = pendingPromptResolve
        pendingPromptResolve = null
        endPrompt(textInputState.value)
        textInputState.value = { ...textInputState.value }
        resolve(typed)
        return
      }
      // god-tool / server prompt REPL (Region.PROMPT_REPLY): send the FULL line back —
      // including the prompt prefix the server matches on (e.g. "Edit: ") — then leave
      // prompt mode. The server re-sends PROMPT_USER_$ for the next command; an empty line
      // (prefix only) tells it to exit. One-shot per prompt, mirroring the C64 path.
      const regionRef = world.region?.ref
      if (regionRef) transport.send({ op: "PROMPT_REPLY", to: regionRef, text: payload.text })
      endPrompt(textInputState.value)
      textInputState.value = { ...textInputState.value }
      return
    }
    // Gate new social actions while the cursor is busy/blinking — keyboard.m bails on
    // command_selected, so typed speak/ESP were locked too. (Prompt replies above are the
    // continuation of an in-flight command, not a new one, so they already returned.)
    if (busy.value) return
    // C64 talk:: clears the line after send_string; ESP reply handled via getResponse.
    clearTextLine(textInputState.value)
    textInputState.value = { ...textInputState.value }
    armSpeakReply()

    if (payload.kind === "speak") {
      // keyboard.m get_key: ENTER (return_key, not awaiting input) sets command_selected = 6
      // (TALK) and flashes the cursor — the typed line is dispatched as the TALK verb on the
      // object UNDER THE CURSOR, not an unconditional SPEAK-to-self. Talking at a teleport /
      // elevator / vendo / bureaucrat / Oracle hits its own talk handler; region / ground /
      // avatar resolve to generic_broadcast (the near-universal default = a plain SPEAK).
      // Off-region (driving the soft keyboard) the cursor is out of bounds, so target the last
      // in-region object instead — lets the soft kb talk to the fountain/teleport you tapped.
      // lastTarget defaults to (and reverts to) the REGION, so plain talk broadcasts to the room.
      const pick = dispatchClient ? keyboardTargetPick() : null
      // ENTER sets command_selected = 6 (TALK) and flashes the cursor (keyboard.m get_key) —
      // so speaking arms the busy/blink interlock like any other command.
      withBusy(async () => {
        if (pick?.noid != null) {
          return dispatchVerb({ world, dispatch, dispatchClient, verb: ACTION_TALK, noid: pick.noid, args: { text: payload.text }, pick })
        }
        // Nothing under the cursor (pointer never placed in-region) → broadcast to the room.
        transport.send({ op: "SPEAK", to: avatarRef, esp: 0, text: payload.text })
      })
      return
    }

    // ESP continuation / exit — private channel, sent to our own avatar (text_handler ESP_talk).
    const msg = payload.kind === "esp-exit"
      ? { op: "ESP", to: avatarRef, esp: 1, text: "" }
      : payload.kind === "esp" ? { op: "ESP", to: avatarRef, esp: 1, text: payload.text } : null
    if (!msg) return
    withBusy(async () => {
      if (!transport.send(msg)) {
        console.warn("[live] text submit: transport not connected")
        return
      }
      // avatar_talk.m / generic_broadcast.m: sound ESP_MESSAGE_SENT after each v_ESP_talk.
      playEspSound(ESP_MESSAGE_SENT)
    })
  }
  // context is optional — omitted, the server lands the avatar wherever they last were.
  const connect = async (ws, context, user) => {
    if (!ws || !user) {
      status.value = { kind: "error", text: "missing avatar name" }
      return
    }
    try {
      if (!hs) {
        if (SOUND_TRACE) console.log("[sound-trace] Connect: initializing habisound…")
        // The AudioContext was created + resumed in the title's first click
        // (ensureGestureAudioContext) and is shared via getSoundEngine — adopt it, do NOT
        // make a fresh (suspended) one here.
        hs = await getSoundEngine()
        installFocusResume(() => hs)
        // Fallback if the title gesture was skipped (e.g. a direct-connect entry): resume on
        // the next pointer/key gesture.
        const armResume = () => {
          hs?.resume().catch(() => {})
          window.removeEventListener("pointerdown", armResume, true)
          window.removeEventListener("keydown", armResume, true)
        }
        window.addEventListener("pointerdown", armResume, true)
        window.addEventListener("keydown", armResume, true)
        if (SOUND_TRACE) console.log("[sound-trace] Connect: audioContext =", hs.ctx?.state)
      }
      // Best-effort resume — NEVER awaited. Safari won't settle ctx.resume() without active
      // user activation, so awaiting it here hung the whole connection ("stuck at ready —
      // set parameters and Connect"). Sound is optional and must not gate the transport.
      hs?.resume().catch(() => {})
    } catch (e) {
      console.warn("[sound] init failed — continuing without sound", e)
      hs = null
    }
    if (transport) transport.close()
    if (typeof world.clear === "function") world.clear()
    avatarMotion.clear()
    objects.value = []
    clearBalloonState(balloonState.value)
    balloonState.value = { ...balloonState.value }
    clearTextLine(textInputState.value)
    textInputState.value = { ...textInputState.value }
    if (untrackBalloons) untrackBalloons()
    untrackBalloons = trackAvatarsForBalloons(balloonState.value, world)
    presentation = buildPresentationClient({
      hs, world, classes, avatarMotion, refresh, balloons,
    })
    if (typeof world.setClient === "function") {
      world.setClient(presentation)
    } else {
      world._client = presentation
      console.warn("[live] world.setClient missing — using _client directly (hard-refresh if habiworld is stale)")
    }
    if (SOUND_TRACE) console.log("[sound-trace] Connect: world client registered (behavior sound/chore)")
    status.value = { kind: "", text: `connecting to ${ws}…` }
    let gotMsg = false
    // Why the server ended the session, if it said ({to:"session", op:"exit", why}) — e.g. the
    // bridge refusing a new avatar name (whycode "badname"). Shown instead of a bare "disconnected".
    let exitWhy = ""
    const applyInbound = (m) => {
      if (m.op === "exit" && m.to === "session") {
        exitWhy = typeof m.why === "string" ? m.why : ""
        return
      }
      // AUTO_TELEPORT_$: elko's "you've been teleported, finish the move" notice for
      // server-initiated transits (accept-invite, magic items, turfsetting). The C64 firmware
      // replies NEWREGION direction=AUTO_TELEPORT_DIR (4); elko then reads the pre-saved
      // to_region and emits the real changeContext, kicking off the normal transit cycle.
      // Region transit is a client capability (habiworld leaves it to us, like changeRegion);
      // mirrors habibot.js. passage_id=0 — no door involved.
      if (m.op === "AUTO_TELEPORT_$") {
        if (world.me?.ref) transport.send({ op: "NEWREGION", to: world.me.ref, direction: 4 })
        return
      }
      // HATCHERY_$: the bridge has streamed the synthetic customizer make-storm (Avatar + worn
      // head) and now tells us to enter the new-Avatar customizer (Main/custom.m) with the eight
      // selectable head styles. Not a world-state op — drive the mode from here.
      if (m.op === "HATCHERY_$") {
        startHatchery(m.heads)
        return
      }
      // PROMPT_USER_$ (C64 MESSAGE_PROMPT_USER): server-driven text prompt — the god tool's
      // "Edit:" REPL, hatchery onboarding, sign editing, etc. Show the prompt in the input
      // line (setPromptLine locks the prefix via leftBound; the user types after it); the
      // submitted line goes back via PROMPT_REPLY (onTextSubmit). Not a world-state op.
      if (m.op === "PROMPT_USER_$") {
        // The server sends "<PROMPT> " — GOD_TOOL_PROMPT + a DISPLAY space (Magical.java).
        // The reply must echo back exactly "<PROMPT><input>": Region.PROMPT_REPLY strips
        // GOD_TOOL_PROMPT.length() ("Edit:" = 5) and treats an empty remainder as "exit".
        // The C64 lets the first typed char OVERWRITE that trailing space (wait_for_text_string),
        // so it transmits "Edit:" + input, never "Edit: " + input. Drop the one trailing space
        // here to match — otherwise the server sees a leading space and no command (or exit,
        // on an empty line) ever matches.
        setPromptLine(textInputState.value, String(m.text ?? "").replace(/ $/, ""))
        textInputState.value = { ...textInputState.value }
        return
      }
      world.apply(m)
      // Busy interlock, co-presence side. My own APPEARING_$ = I've finished loading this region
      // (the C64 here_i_am): hold so co-present clients can load MY avatar before I act. While a
      // command of mine is outstanding, each contained-object make extends the hold ~1s so a slow
      // native C64 can disk-load it. Both are skipped when I'm alone (shouldPace). Idle makes from
      // others (someone grabbing an ATM coin) hit noteMake but no-op — they never freeze my UI.
      if (m.op === "APPEARING_$" && m.appearing === world.me?.noid) {
        // Arrival is no longer a GO (that was leaving the old region) — blink the normal
        // targeting cursor while co-present clients finish loading me.
        busyIcon.value = CURSOR_NORMAL
        busyState.armArrival(nowMs(), shouldPace(world)); refreshBusy()
      } else if (m.op === "make" || m.op === "HEREIS_$") {
        busyState.noteMake(nowMs(), shouldPace(world)); refreshBusy()
      }
      const rec = world.get(m.noid)
      if (m.op === "FIDDLE_$" && m.offset === 9) {
        avatarMotion.noteServerFacing(m.noid)
      } else {
        avatarMotion.onOp(m, rec?.mod?.orientation ?? 0, rec?.mod?.activity ?? rec?.mod?.action ?? 129)
      }
    }
    transport = new Transport({
      url: ws,
      // 7d: pace outbound to an effective C64 line rate (default 600 baud) so request bursts
      // can't overflow a co-present C64's serial buffer. ?baud=0 disables; ?baud=N overrides.
      baud: qNum("baud", 600),
      onMessage: (m) => {
        gotMsg = true
        const traceChore = SOUND_TRACE && (m.op === "PLAY_$"
          || (m.op?.endsWith?.("$") && m.op !== "WALK$" && m.op !== "FIDDLE_$"))
        if (traceChore) {
          const fromRec = m.from_noid != null ? world.get(m.from_noid) : null
          console.log("[sound-trace] ws inbound:", m.op, {
            type: m.type,
            noid: m.noid,
            from_noid: m.from_noid,
            from_in_world: fromRec ? fromRec.type : (m.from_noid != null ? "(missing)" : null),
            sfx_number: m.sfx_number,
          })
        }
        applyInbound(m)
      },
      onOpen: () => {
        status.value = { kind: "online", text: `connected — entering as ${user}…` }
        transport.enterContext(context, user) // context may be null → server uses last region
      },
      onClose: () => {
        status.value = {
          kind: "error",
          text: exitWhy
            ? exitWhy
            : gotMsg
            ? "disconnected"
            : "WebSocket closed with no data — is bridge_v2 up? (docker compose up -d bridge_v2)",
        }
      },
      onError: () => { status.value = { kind: "error", text: `connection error — is the websocketProxy up at ${ws}?` } },
    })
    transport.onReply((reply) => {
      if (!speakReplyPending || reply.esp === undefined) return
      speakReplyPending = false
      if (speakReplyTimer) clearTimeout(speakReplyTimer)
      const wasEsp = textInputState.value.espMode
      applyEspReply(textInputState.value, reply.esp)
      const nowEsp = textInputState.value.espMode
      if (!wasEsp && nowEsp) playEspSound(ESP_ACTIVATES)
      else if (wasEsp && !nowEsp) playEspSound(ESP_DEACTIVATES)
      textInputState.value = { ...textInputState.value }
    })
    dispatchClient = buildDispatchClient({ transport, presentation, world, requestTextInput: requestTextInputUI })
    const habitatVerb = (verb, noid, args) => dispatchVerb({
      world, dispatch, dispatchClient, verb, noid, args: args ?? {},
    })
    globalThis.habitatVerb = habitatVerb
    globalThis.habitatDo = (noid, args) => habitatVerb(ACTION_DO, noid, args)
    globalThis.habitatRdo = (noid, args) => habitatVerb(ACTION_RDO, noid, args)
    globalThis.habitatGo = (noid, args) => habitatVerb(ACTION_GO, noid, args)
    globalThis.habitatGet = (noid, args) => habitatVerb(ACTION_GET, noid, args)
    globalThis.habitatPut = (noid, args) => habitatVerb(ACTION_PUT, noid, args)
    globalThis.habitatTalk = (noid, args) => habitatVerb(ACTION_TALK, noid, args)
    globalThis.habitatVerbAt = (verb, canvasX, canvasY, args, scale = 3) => {
      const pick = adapter.pickRegionTarget(pickState, canvasX, canvasY, scale)
      if (!pick) return Promise.resolve({ ok: false, reason: "no-target" })
      if (pick.noid == null) return Promise.resolve({ ok: false, reason: "no-noid" })
      return dispatchVerb({ world, dispatch, dispatchClient, verb, noid: pick.noid, args: args ?? {}, pick })
    }
    // Test hook: pop the inventory grid for any container noid (the real flow is GET on
    // an open container, which the behavior routes through ctx.pickFromContainer).
    globalThis.habitatInventory = (noid) =>
      pickFromContainerUI(noid).then((picked) => (console.log("[inventory] picked:", picked), picked))
    // Submit the five customization bytes (MESSAGE_customize = 4) and resolve to the host's
    // success flag (custom.m customize_reply: nonzero = enter the world, zero = restart).
    // NOTE: the wire shape on the JSON path is the bridge gap we'll close next — the C64
    // hatchery lives in the binary protocol (client_session.go handleHatcheryCustomize). This
    // sends the op + 5 args to the region and trusts the reply's success flag; adjust to match
    // whatever the bridge ends up emitting/accepting over JSON.
    onCustomizeSubmit = async (payload) => {
      const to = world.region?.ref || world.me?.ref
      if (!to) return false
      try {
        const reply = await transport.sendForReply({ op: "CUSTOMIZE", to, custom: payload })
        const ok = reply?.err ? false : (reply?.success ?? true)
        // On success the host streams the real Turf make-storm; drop back to region mode so the
        // new region renders (a changeContext would also reset it via resetForRegion).
        if (ok) modeState.value = { mode: MODE_REGION }
        return ok
      } catch (e) {
        console.warn("[hatchery] CUSTOMIZE reply failed:", e)
        return false
      }
    }
    transport.connect()
  }
  let onCustomizeSubmit = async () => false

  // Enter the Hatchery customizer (Main/custom.m) for the current Avatar. The bridge drives
  // this on a brand-new user: it streams the synthetic make-storm (Avatar + worn head) then a
  // HATCHERY_$ signal carrying the eight selectable head styles (applyInbound below). It needs
  // the make-storm in place (world.me + a worn head record). On CUSTOMIZE success the real Turf
  // make-storm follows and we drop back to region mode. `heads` falls back to the canonical
  // pre-randomized set only if the signal ever arrives without them.
  const startHatchery = (heads) => {
    const avatar = world.me
    if (!avatar) { console.warn("[hatchery] no avatar in world yet"); return false }
    const head = world.contentsOf(avatar.noid).find((o) => /head/i.test(o.type))
    if (!head) { console.warn("[hatchery] avatar has no worn head record"); return false }
    customizeParams.value = {
      avatarNoid: avatar.noid,
      headNoid: head.noid,
      heads: (heads && heads.length ? heads : HATCHERY_HEAD_STYLES).map((style) => ({ style })),
    }
    modeState.value = { mode: MODE_CUSTOMIZE }
    return true
  }

  // The inner dispatch (the busy interlock is owned by the withBusy wrapper at the call sites).
  const runRegionVerb = async (verb, { canvasX, canvasY, scale }, label) => {
    if (!dispatchClient) return
    try {
      // (was dispatchVerbAtPick) — pick via the adapter, then the agnostic dispatchVerb. Same guards.
      const pick = adapter.pickRegionTarget(pickState, canvasX, canvasY, scale)
      if (!pick) return { ok: false, reason: "no-target" }
      if (pick.noid == null) return { ok: false, reason: "no-noid" }
      const result = await dispatchVerb({ world, dispatch, dispatchClient, verb, noid: pick.noid, args: {}, pick })
      // A non-ok result is normal gameplay feedback, not a problem: "locked" (a
      // locked door), "beep"/"server-denied" (the C64 boing for a no-op DO), etc.
      // The in-game beep/balloon IS the feedback; keep this at debug so it's there
      // when developing (DevTools "Verbose") without spamming the console in play.
      if (!result?.ok && result?.reason !== "not-ready") {
        console.debug(`[live] ${label}:`, result?.reason ?? result)
      }
      return result
    } catch (e) {
      console.warn(`[live] ${label} failed:`, e)
    }
  }

  const onRegionCommand = ({ command, cursorState, label, canvasX, canvasY, scale, habitatX }) => {
    if (busy.value || !dispatchClient) return
    // Remember the object we just acted on (clicked / verbed / tapped) as the off-region target
    // for later keyboard commands (soft-kb RETURN-talk, F7). Only when it resolves to a real
    // object — tapping empty ground to walk shouldn't clear the last object target.
    const tpick = adapter.pickRegionTarget(pickState, canvasX, canvasY, scale)
    if (tpick?.noid != null) lastTarget = { noid: tpick.noid, canvasX, canvasY, scale }
    return withBusy(async () => {
      // C64 actions.m face_cursor → change_facing (gestures.m): turn toward the cursor BEFORE the
      // command. That isn't just local — change_facing also sends MESSAGE_posture so neighbors see
      // the new facing. faceCursor returns the POSTURE pose iff the facing actually changed.
      const facePose = dispatchClient.faceCursor?.(habitatX)
      if (facePose != null && world.me?.ref) {
        transport.send({ op: "POSTURE", to: world.me.ref, pose: facePose })
      }
      const verb = actionFromCommand(command)
      return runRegionVerb(verb, { canvasX, canvasY, scale }, label)
    }, cursorState ?? CURSOR_STOP) // blink the picked verb's icon
  }

  // Walk-off-edge transit. The C64 clamped the joystick cursor at the playfield boundary; a GO
  // there ran region_change (actions.m:841), which derived the transit direction purely from
  // WHICH screen edge the cursor sat on and let the server apply the region's orientation. We
  // reproduce that with chevrons running the full length of each frame side (outside the region
  // canvas, so they use the OS pointer and never steal an in-region GO coordinate): a click maps
  // to a point along that edge, clamps the cross-axis to the in-game boundary, and dispatches GO
  // there exactly as if that spot had been clicked in-region. Direction then falls out of the
  // edge + the object's own GO behavior — no cardinal-vs-region-relative math here. 'up' is the
  // sky (clicked in-region).
  // Walk-off-edge: the renderer maps the edge (+ the click event) to an in-region GO coordinate
  // (2D: a point clamped to the walkable band, from the chevron's geometry); we then reproduce the
  // C64 region_change — GO/walk to that edge coordinate, THEN transit via the agnostic changeRegion.
  const onEdgeClick = (edge) => async (e) => {
    if (busy.value || !dispatchClient || !world.me) return
    const coord = adapter.edgeCoord?.(edge, e, world.region) // { cx, cy, scale } | null
    if (coord) cursorWarp.value = { x: coord.cx, y: coord.cy } // snap the (2D) cursor to the destination
    return withBusy(async () => {
      // Walk to the edge (a GROUND trapezoid GO is now a real walk — see habiworld trap_go).
      if (coord) await runRegionVerb(ACTION_GO, { canvasX: coord.cx * coord.scale, canvasY: coord.cy * coord.scale, scale: coord.scale }, `edge-${edge}`)
      // Let the walk ANIMATION finish before leaving (walkTo only awaits the WALK reply) — else the
      // transit fires mid-walk. Same settle the command interlock uses below.
      if (world.me?.noid != null) await avatarMotion.whenIdle?.(world.me.noid)
      await dispatchClient.changeRegion(edge)
    }, CURSOR_GO) // exiting the region is a GO — blink the GO icon, not the last verb
  }

  // The whole client: no connect form. The avatar name comes from the launch screen; we connect
  // once on mount with no context, so the server places the avatar at its last region.
  const App = ({ avatarName }) => {
    useEffect(() => { connect(wsDefault(), null, avatarName) }, [])
    const objs = objects.value
    const st = status.value
    const region = objs.find((o) => o.type === "context")
    const mode = modeState.value
    // Edge-transit chevrons show only when standing in a region (not over a modal display) — and only
    // when the renderer doesn't draw its OWN edge affordances (the 3D adapter renders perspective
    // wedges inside its RegionView instead; adapter.rendersOwnEdges).
    const showEdges = region && dispatchClient && mode.mode === MODE_REGION && !adapter.rendersOwnEdges
    // Side chevrons span only the walkable band — from the region's bottom edge up by `depth` —
    // so they read as "walk off the ground edge", not the sky. canvasY is 1:1 with habitat y, so
    // the band is `depth` px tall (×scale). The region render sits one text-input line (8px×scale)
    // above the viewport bottom, so bottom-align with that margin to track the graphics band.
    const sideChevStyle = adapter.sideChevronStyle?.(region) ?? ""
    balloonState.value.revision
    textInputState.value.revision
    avatarMotion.tick.value
    return html`
      <div class=${"statusbar " + st.kind}><span class="dot"></span>${st.text}</div>
      <div class="region-frame" style="align-self:center;">
        ${showEdges ? html`<button class="edge-chevron left" style=${sideChevStyle} title="Walk off the left edge" onClick=${onEdgeClick("left")}>◀</button>` : null}
        <div class="habitat-viewport" style="background:#000;">
        <${Scale.Provider} value=${3}>
          <${BalloonStage}
            stateSignal=${balloonState}
            textInput=${region && mode.mode !== MODE_INVENTORY && mode.mode !== MODE_TEXT && mode.mode !== MODE_CUSTOMIZE
              ? {
                  Line: TextInputLine,
                  stateSignal: textInputState,
                  onSubmit: onTextSubmit,
                  enabled: true,
                }
              : null}>
            ${!region
              ? html`<div style="color:#9a9aa6; padding:8px;">${transport ? "waiting for make-storm…" : "not connected"}</div>`
              : mode.mode === MODE_INVENTORY
                ? html`<${InventoryView}
                    objects=${objs}
                    containerNoid=${mode.containerNoid}
                    onSelect=${(noid) => resolveMode(noid)}
                    onAbort=${() => resolveMode(null)} />`
                : mode.mode === MODE_TEXT
                  ? html`<${TextView} text=${mode.text} onExit=${() => resolveMode(null)} />`
                  : mode.mode === MODE_CUSTOMIZE
                  ? html`<${CustomizeView}
                      regionView=${adapter.RegionView}
                      objects=${objs}
                      avatarMotion=${avatarMotion}
                      pickState=${pickState}
                      world=${world}
                      avatarNoid=${customizeParams.value?.avatarNoid}
                      headNoid=${customizeParams.value?.headNoid}
                      heads=${customizeParams.value?.heads}
                      showPanel=${showHatcheryPanel}
                      onSubmit=${onCustomizeSubmit} />`
                  : html`<${adapter.RegionView}
                    objects=${objs}
                    avatarMotion=${avatarMotion}
                    pickState=${pickState}
                    world=${world}
                    regionInput=${{
                      Cursor: adapter.Cursor,
                      enabled: !!dispatchClient,
                      busy,
                      busyIcon,
                      cursorWarp,
                      onCommand: onRegionCommand,
                      onMove: (c) => { lastCursor = c; cursorInBounds = true },
                      onBounds: (v) => { cursorInBounds = v },
                      onEdge: onEdgeClick, // a renderer that draws its OWN edge affordances (3D wedges) invokes this
                    }} />`}
          <//>
        <//>
        </div>
        ${showEdges ? html`<button class="edge-chevron right" style=${sideChevStyle} title="Walk off the right edge" onClick=${onEdgeClick("right")}>▶</button>` : null}
        ${showEdges ? html`<button class="edge-chevron down" title="Walk off the bottom edge" onClick=${onEdgeClick("down")}>▼</button>` : null}
      </div>
      ${region
        ? html`<div class="osk-dock">
            ${showKeyboard.value
              ? html`<${OnScreenKeyboard} onClose=${() => { showKeyboard.value = false }} />`
              : html`<button class="osk-toggle" title="Show on-screen keyboard"
                  onClick=${() => { showKeyboard.value = true }}>⌨</button>`}
          </div>`
        : null}
      <${errors} />`
  }

  return App
}

// Boot: show the C64 title sequence (title.js) immediately — it loads instantly and supplies the
// click gesture audio needs — while the renderer adapter (heavy: region decoders / Three) and the
// shared shell load in the background. The title's "press any key" is gated on the load finishing.
// `makeAdapter` is the renderer's factory (sync or async); the 2D and 3D entry files each pass
// their own. Exported so both lib/live.js (2D) and lib/live3d.js (3D) are ~thin entries.
export function boot(makeAdapter) {
  const root = document.getElementById("app")
  const loadedApp = signal(null)
  const loadError = signal(null)
  const avatarName = signal(null) // set when the player enters their name on the launch screen
  Promise.resolve(makeAdapter())
    .then((adapter) => { adapter.installFit?.(root); return createClientShell(adapter) })
    .then((App) => { loadedApp.value = App })
    .catch((e) => { loadError.value = e; console.error(e) })

  const Boot = () => {
    if (loadError.value) {
      return html`<div style="color:#d8604a; padding:12px;">error: ${loadError.value.message}</div>`
    }
    if (avatarName.value && loadedApp.value) {
      const App = loadedApp.value
      return html`<${App} avatarName=${avatarName.value} />`
    }
    // The title gates on the load (ready), then prompts for the avatar name; entering it both
    // dismisses the curtain and starts the client (App auto-connects with that name).
    return html`<${TitleScreen}
      ready=${!!loadedApp.value}
      onProceed=${(name) => { avatarName.value = name }} />`
  }

  render(html`<${Boot} />`, root)
}