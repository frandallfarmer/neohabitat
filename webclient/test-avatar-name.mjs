// Avatar-name rule (lib/avatar-name.mjs) — mirrors bridge_v2's validAvatarName; see
// bridge_v2/bridge/avatar_name_test.go for the server-side twin of these cases.
import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import {
  AVATAR_NAME_PATTERN,
  INVALID_AVATAR_NAME_MESSAGE,
  avatarNameProblem,
} from "./lib/avatar-name.mjs"

const MAX = 14
const cp = (...codes) => String.fromCodePoint(...codes) // keep invisible characters out of the source

for (const ok of ["Randy", "c64 noob", "Ya Mama", "O'Brien", "Mr. X", "a_b-c", "69", "Z", "18511030436"]) {
  assert.equal(avatarNameProblem(ok, MAX), null, `rejected legitimate name ${JSON.stringify(ok)}`)
}

// Names real players tried on 2026-12-07/08, plus other non-ASCII. The emoji are the ones that
// used to reach Elko and crash its UTF-8 decoder.
const ICE = cp(0x1f9ca)
for (const bad of [
  ICE, cp(0x1f913), ICE + ICE + ICE, "a" + ICE, "Bob" + cp(0x1f600),
  cp(0x54c8, 0x54c8, 0x54c8), // three CJK characters
  "kiyo" + cp(0xff01), // fullwidth exclamation
  "n" + cp(0x2006) + "s", // six-per-em space
  "caf" + cp(0xe9), "e" + cp(0x301), cp(0xfeff) + "Bob", "Bob" + cp(0x200b),
  String.fromCharCode(0xd83e), // lone surrogate
  "",
  " leading space", "-leading punct", "'leading quote", "tab\there",
]) {
  assert.equal(avatarNameProblem(bad, MAX), INVALID_AVATAR_NAME_MESSAGE,
    `accepted bad name ${JSON.stringify(bad)}`)
}

// Length is still the existing 14-char web limit, reported with the existing wording.
assert.equal(avatarNameProblem("abcdefghijklmn", MAX), null)
assert.equal(avatarNameProblem("abcdefghijklmno", MAX), "Avatar names are 14 characters or fewer.")
// An emoji gets the character message, not a confusing length one.
assert.equal(avatarNameProblem(ICE.repeat(8), MAX), INVALID_AVATAR_NAME_MESSAGE)

// The refusal itself must be displayable: printable ASCII only.
assert.match(INVALID_AVATAR_NAME_MESSAGE, /^[\x20-\x7e]+$/)

// Stay in lockstep with the bridge, which is the authority: same pattern, same refusal text.
const go = readFileSync(new URL("../bridge_v2/bridge/client_session.go", import.meta.url), "utf8")
const goPattern = go.match(/validAvatarName = regexp\.MustCompile\(`([^`]+)`\)/)
assert.ok(goPattern, "validAvatarName not found in client_session.go")
assert.equal(goPattern[1], AVATAR_NAME_PATTERN.source, "pattern drifted from bridge_v2 validAvatarName")
const goWhy = go.match(/const invalidAvatarNameWhy = ((?:"[^"]*"\s*\+?\s*)+)/)
assert.ok(goWhy, "invalidAvatarNameWhy not found in client_session.go")
const goWhyText = (goWhy[1].match(/"[^"]*"/g) || []).map((s) => s.slice(1, -1)).join("")
assert.equal(goWhyText, INVALID_AVATAR_NAME_MESSAGE, "refusal text drifted from bridge_v2")

console.log("test-avatar-name: ok")
