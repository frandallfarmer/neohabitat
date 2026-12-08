// Avatar-name rule, shared by the title-screen prompt (title.js) and test-avatar-name.mjs.
//
// This MIRRORS bridge_v2's validAvatarName (bridge_v2/bridge/client_session.go) — the bridge is
// the authority and refuses any new avatar whose name fails it; this copy only lets the player
// fix the name before connecting instead of being bounced. Keep the two in sync.
//
// Printable ASCII only: the 1986 C64 client can't display anything else (no accented letters,
// no CJK, and certainly no emoji — they didn't exist yet). Emoji are worse than undisplayable:
// as 4-byte UTF-8 they also crash Elko's UTF-8 decoder if they ever reach it.
export const AVATAR_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9 ._'-]{0,31}$/

// Same wording as the bridge's refusal (invalidAvatarNameWhy), so a player sees one rule.
export const INVALID_AVATAR_NAME_MESSAGE =
  "Avatar names must start with a letter or digit and use only " +
  "the letters A-Z, digits 0-9, spaces, and . _ ' - (no emoji or accented letters)."

// Returns null if `name` is acceptable, else the message to show. The character rule is checked
// before the length so an emoji name gets the useful message (an emoji also counts as 2 in
// String.length, which made the old length-only check misleading).
export function avatarNameProblem(name, maxLen) {
  if (!AVATAR_NAME_PATTERN.test(name)) return INVALID_AVATAR_NAME_MESSAGE
  if (maxLen && name.length > maxLen) return `Avatar names are ${maxLen} characters or fewer.`
  return null
}
