package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

// validAvatarName gates new-user creation in ensureUserCreated. Names that
// fail are refused a user doc (and therefore a turf); existing users are
// never checked against it.
func TestValidAvatarName(t *testing.T) {
	accept := []string{
		"Randy",
		"c64 noob",
		"webclient2549",
		"hatchtest1782755507633",
		"Ya Mama",
		"O'Brien",
		"Mr. X",
		"a_b-c",
		"69",
		"Z",
	}
	for _, name := range accept {
		if !validAvatarName.MatchString(name) {
			t.Errorf("validAvatarName rejected legitimate name %q", name)
		}
	}

	reject := []string{
		"",
		" leading space",
		"-leading punct",
		"'leading quote",
		"name\x00with nul",
		"name\twith tab",
		"caf\xc3\xa9",
		"12345678901234567890123456789012X", // 33 chars
		// The first bytes of a TLS ClientHello, as sent by internet scanners
		// to the binary port — the exact garbage that was minting users.
		"z\x16\x03\x01\x02\x00\x01\x00\x01\xfc\x03\x03",
		"Z*\x00\xba\xba\xc0\x12\xc0\x13\xc0\x07\xc0'\xcc\x14",
		// Names tried by real web/mobile players on 2026-12-07/08. None can be
		// shown by the 1986 client. The non-BMP ones (emoji, 4-byte UTF-8) also
		// kill Elko's UTF-8 decoder if relayed, so they must never reach it.
		// Written as escapes so no invisible characters live in this file.
		"\U0001F9CA",                           // ice cube emoji
		"\U0001F913",                           // nerd face emoji
		"a\U0001F9CA",                          // ASCII + emoji
		"Bob\U0001F600",                        // grinning face emoji
		"\xe5\x93\x88\xe5\x93\x88\xe5\x93\x88", // three CJK characters
		"kiyo\xef\xbc\x81",                     // U+FF01 fullwidth exclamation
		"n\xe2\x80\x86s\xe2\x80\x86s",          // U+2006 six-per-em space
		"e\xcc\x81",                            // U+0301 combining acute accent
		"\xef\xbb\xbfBob",                      // U+FEFF byte-order mark
		"Bob\xe2\x80\x8b",                      // U+200B zero-width space
		"\xed\xa0\xbd",                         // lone UTF-16 surrogate as (invalid) UTF-8
		"\xf0\x9f\xa7",                         // truncated 4-byte sequence
	}
	for _, name := range reject {
		if validAvatarName.MatchString(name) {
			t.Errorf("validAvatarName accepted garbage name %q", name)
		}
	}
}

// The JSON path decides "end the session, don't relay" with errors.Is, so the
// refusal ensureUserCreated returns must keep wrapping the sentinel.
func TestInvalidAvatarNameErrorIsSentinel(t *testing.T) {
	err := fmt.Errorf("%w %q", errInvalidAvatarName, "\U0001F9CA")
	if !errors.Is(err, errInvalidAvatarName) {
		t.Fatalf("refusal %v does not wrap errInvalidAvatarName", err)
	}
	if errors.Is(errors.New("mongo: no reachable servers"), errInvalidAvatarName) {
		t.Fatal("unrelated error matched errInvalidAvatarName")
	}
}

// A refused web-client name: the client gets a session-exit explaining the
// rule, NOTHING is written to Elko (an emoji name used to reach it and kill
// its UTF-8 decoder), and the session tears down with the silent-reconnect
// path suppressed.
func TestRefuseInvalidAvatarNameEndsSessionWithoutElko(t *testing.T) {
	sess, clientRC, elkoRC := newJsonTestSession(t, nil)
	sess.userRef = "user-\U0001F9CA"

	sess.stateMu.Lock()
	sess.refuseInvalidAvatarNameLocked()
	sess.stateMu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		clientRC.mu.Lock()
		closed := clientRC.closed
		clientRC.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("client connection was not closed after refusal")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if got := elkoRC.Written(); len(got) != 0 {
		t.Fatalf("refused name leaked to Elko: %q", got)
	}

	line := bytes.TrimSpace(clientRC.Written())
	var exit map[string]string
	if err := json.Unmarshal(line, &exit); err != nil {
		t.Fatalf("client did not get a JSON exit message: %q (%v)", line, err)
	}
	want := map[string]string{"to": "session", "op": "exit", "whycode": "badname", "why": invalidAvatarNameWhy}
	for k, v := range want {
		if exit[k] != v {
			t.Errorf("exit[%q] = %q, want %q", k, exit[k], v)
		}
	}

	sess.closeMutex.Lock()
	forced, done := sess.elkoForcedExit, sess.doneClosed
	sess.closeMutex.Unlock()
	if !forced {
		t.Error("elkoForcedExit not set: an Elko EOF could still trigger a silent reconnect")
	}
	if !done {
		t.Error("session not flagged as closing")
	}
}

// The refusal text must itself be plain printable ASCII — it is shown by a
// client that renders the C64 character set.
func TestInvalidAvatarNameWhyIsASCII(t *testing.T) {
	for i, r := range invalidAvatarNameWhy {
		if r < 0x20 || r > 0x7e {
			t.Fatalf("invalidAvatarNameWhy has non-printable-ASCII rune %U at %d", r, i)
		}
	}
}
