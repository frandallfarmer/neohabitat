package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
	"io"
	"math/rand"
	"net"
	"net/textproto"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frandallfarmer/neohabitat/bridge_v2/observability"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// nextSessionID is a process-wide monotonic counter used as a stable
// session handle. Reused as the OTel session_id attribute and as a
// structured-log field on every line emitted from a session goroutine.
// We avoid uuid to keep deps small; the counter resets on restart but
// timestamp + ip is plenty to disambiguate across restarts.
var nextSessionID uint64

const MaxClientMessages = 500

// maxUnprovenElkoReconnects caps how many Elko connections in a row silent
// recovery may open without one of them getting the avatar into a region.
// This is a count, not a time limit. See recoverElkoConnection.
const maxUnprovenElkoReconnects = 5

var ElkoMsgTerminator = []byte("\n\n")

type outboundElkoMessage struct {
	msg       *ElkoMessage
	rawJSON   []byte
	writeDone chan error
	// connGen, when non-zero, ties the message to one Elko connection:
	// elkoWriter drops it if that connection has since been replaced. Only
	// recovery's own entercontext uses it, because each recovery pass sends a
	// fresh one and a leftover would enter the region twice.
	connGen uint64
}

type habiproxyHatcheryStateMessage struct {
	To      string `json:"to"`
	Op      string `json:"op"`
	State   string `json:"state"`
	Avatar  string `json:"avatar"`
	User    string `json:"user"`
	Session string `json:"session"`
}

type ClientSession struct {
	Avatar             *HabitatMod
	Online             bool
	NoidClassList      []uint8
	NoidContents       map[uint8][]uint8
	ObjectStateBundles *HabBuf
	RefToNoid          map[string]uint8
	UserName           string

	// stateMu serializes access to session state shared between the Run
	// goroutine (handleClientMessage) and the elkoReader goroutine
	// (handleElkoMessage). It guards: objects, RefToNoid, objectNoidOrder,
	// contentsVector, replySeq, replyEncoder, nextRegion, nextRegionSet,
	// firstConnection, waitingForAvatar, waitingForAvatarContents, otherNoid,
	// otherContents, otherRef, avatarNoid, UserName, Online, regionRef,
	// userRef, Avatar, ref, user.
	stateMu    sync.Mutex
	avatarNoid *uint8
	bridge     *Bridge
	qlinkMode  bool // true => Habilink/QLink wire protocol, false => legacy colon-prefix
	// qlinkMu guards qlinkInSeq/qlinkOutSeq. Intentionally separate from
	// stateMu so the QLink TX path (sendQLinkHabitatAction) can update the
	// output sequence under handleClientMessage, which is already holding
	// stateMu. sync.Mutex is non-reentrant, and folding these fields into
	// stateMu produced a deadlock right after logging "->CLIENT" on the
	// IM_ALIVE short-circuit path.
	qlinkMu     sync.Mutex
	qlinkInSeq  byte // sequence number of last received QLink Action (peer's send seq)
	qlinkOutSeq byte // sequence number of next QLink Action we will send
	// QLink reliable delivery (guarded by qlinkMu). bridge_v2 originally had
	// NO retransmission, so a single dropped region packet hung the C64
	// forever ("infinite region transfer"). qlinkSentWindow holds un-ACKed
	// Action frames in send order; the C64 piggybacks its last-received seq
	// on every frame, so we free acked frames and resend the rest when it
	// falls behind (SequenceError/NAK, or a RecvSeq stuck across heartbeats).
	qlinkSentWindow []qlinkSentFrame
	qlinkLastRecv   byte
	qlinkLastResend time.Time
	// qlinkNakSent debounces our corrupt-frame NAKs, mirroring the C64's
	// NAK_sent flag (mikes_protocol.m): one NAK per noise burst, re-armed
	// by the next valid frame. Guarded by qlinkMu.
	qlinkNakSent      bool
	clientConn        *ClientConnection
	clientReader      *bufio.Reader
	// realClientAddr is the origin address reported by a PROXY protocol v1
	// header from the on-box websocket proxy (pushserver); web sessions
	// otherwise all appear to come from the proxy itself. Empty for direct
	// connections — RealClientAddr() falls back to the socket peer.
	realClientAddr string
	closeMutex        sync.Mutex
	connected         bool
	contentsVector    *ContentsVector
	done              chan struct{}
	doneClosed        bool
	elkoConn          net.Conn
	elkoDone          chan struct{}
	elkoDoneClosed    bool
	elkoSendChan      chan *outboundElkoMessage
	elkoWg            sync.WaitGroup
	firstConnection   bool
	hatcheryPending   bool
	hatcheryCompleted bool
	// hatcheryCapable gates the original-hatchery flow per CONNECTION CAPABILITY,
	// not protocol: binary C64 clients are capable, the web client advertises it
	// via hatchery:true on entercontext, and bots (also JSON-passthrough) are NOT —
	// they can't customize, so they keep the immediate default-avatar path.
	hatcheryCapable bool
	// pendingHatcheryEnter holds a JSON web client's deferred entercontext context
	// while it customizes: a brand-new user has no avatar, so we hold the entry,
	// run the customizer, then enter the real region once CUSTOMIZE creates them.
	pendingHatcheryEnter string
	largeRequestCache    []byte
	nextRegion           string
	nextRegionSet        bool
	log                  zerolog.Logger  // sticky avatar/ip/session_id structured fields
	sessionID            string          // monotonic session handle, also a log + span attribute
	ctx                  context.Context // context carrying the session root span
	span                 trace.Span      // root span for this session, ended in Close()
	jsonPassthrough      bool            // true => client speaks JSON directly to Elko; bridge relays
	// bridgeAutoEnteredContext records the most recent context the
	// bridge entered on the client's behalf (after a server-initiated
	// changeContext in JSON-passthrough mode). Used to suppress the
	// client's redundant entercontext for the same target — bots like
	// habibot send gotoContext() after newRegion() out of legacy
	// compat, but bridge_v2 already handled the entry, so a second
	// entercontext just creates a duplicate user-session in elko and
	// burns noid table slots.
	bridgeAutoEnteredContext string
	objects                  map[uint8]*ElkoMessage
	objectNoidOrder          []uint8
	otherContents            []*ElkoMessage
	otherNoid                *uint8
	otherRef                 string
	packetPrefix             string
	ref                      string
	regionRef                string
	replyEncoder             func(o *ElkoMessage, b *HabBuf, c *ClientSession) bool
	replySeq                 uint8
	user                     *HabitatObject
	userRef                  string
	waitingForAvatar         bool
	waitingForAvatarContents bool
	wg                       sync.WaitGroup
	who                      string

	// presenceAnnounced latches the presence-alert connect hook: `make you:true` fires on
	// EVERY region entry, but only the first one in a session is the login. Guarded by
	// stateMu. Restored true across a tableflip handoff so restored sessions never
	// re-announce.
	presenceAnnounced bool
	// presenceNewUser is set when ensureUserCreated finds no user doc — a brand-new avatar
	// (drives the birth-announcement message). Written where userRef/UserName are (same
	// discipline), read under stateMu at announce time.
	presenceNewUser bool
	// presenceHidden latches elko's HIDDEN_AVATAR nitty_bit from this session's own arrival
	// make, so the presence producer can exclude the avatar from the logins channel and from
	// the in-world count — including when scanning OTHER sessions, which is why it lives here
	// rather than only in presenceConnect. Guarded by stateMu with the rest of the identity.
	presenceHidden bool
	// presenceClosed makes the disconnect record idempotent: Close() can run more than once
	// (multiple error paths call `go c.Close()`). Guarded by closeMutex.
	presenceClosed bool

	// elkoRecovering serializes silent-reconnect attempts triggered by
	// elkoReader EOF and elkoWriter error firing in parallel — without
	// the guard, two recovery goroutines race to close + redial the
	// same elkoConn and leave the session with two live writer
	// goroutines pulling from one elkoSendChan. Accessed with
	// closeMutex held for cheap reuse of an existing mutex.
	elkoRecovering bool

	// elkoRecoveryPending records that the CURRENT Elko connection dropped
	// while a recovery was already running, so the running recovery must do
	// another pass before it finishes. Guarded by closeMutex.
	elkoRecoveryPending bool

	// elkoConnGen numbers the Elko connections. Each recovery pass bumps it,
	// so a late error from a connection already being replaced is recognized
	// as stale. Guarded by closeMutex.
	elkoConnGen uint64

	// elkoConnCtx is cancelled when the current connection's elkoWriter must
	// stop, or has stopped. Unlike a one-shot send on elkoDone, a cancel
	// cannot be missed by a busy writer. Guarded by closeMutex; read through
	// elkoConnState.
	elkoConnCtx    context.Context
	elkoConnCancel context.CancelFunc

	// elkoUnprovenReconnects counts recovery passes since our avatar last
	// arrived in a region (`make` with you:true). Guarded by stateMu.
	elkoUnprovenReconnects int

	// elkoRecoverRegion is the region recovery is trying to re-enter, kept
	// until the avatar arrives. enterContext wipes nextRegion, so without this
	// a second pass would fall back to the OLD region. Guarded by stateMu.
	elkoRecoverRegion string

	// elkoForcedExit is set when Elko sends a session `exit` (e.g.
	// whycode:"badcontext" when a bot wanders through a dangling region
	// exit whose target context isn't in the object DB). It makes the
	// elko-side EOF that follows the exit TERMINAL: recoverElkoConnection
	// must NOT silently redial and re-enter the context, or the bridge
	// hot-loops entercontext → badcontext → EOF → reconnect → entercontext
	// forever (~10/sec), hammering Elko. Mirrors the binary path, which
	// already Close()s on a forced exit (handleElkoMessage). Accessed with
	// closeMutex held, like doneClosed / elkoRecovering.
	elkoForcedExit bool

	// restoredSession is true after RestoreSession has rebuilt this
	// ClientSession from a snapshot — i.e. we are about to re-enter the
	// region's elko context on a FRESH elko TCP, and the client already
	// holds a CONTENTS vector from the parent process with noids that
	// the parent assigned. Elko allocates noids dynamically and does NOT
	// pin them across sessions, so its fresh `make` storm carries
	// DIFFERENT noids than the ones the client knows. Without
	// reconciliation: (1) we'd send a second CONTENTS that corrupts the
	// client's noid table, and (2) every subsequent client→elko verb
	// would arrive with a noid the bridge can't resolve to a ref.
	//
	// We address both by: (1) suppressing the post-restore CONTENTS Send
	// in the `ready` handler, and (2) rewriting Elko's freshly-allocated
	// noids back to the saved client noids in unpackHabitatObject so
	// c.objects / c.RefToNoid match the C64's view. The flag is cleared
	// the moment the first post-restore `ready` lands, after which the
	// session resumes normal Elko-noid-equals-client-noid operation.
	restoredSession bool

	// savedRefToNoid preserves the snapshot's ref→noid map across the
	// initializeState() wipe that enterContext triggers. Lookup target
	// during the post-restore make storm: any ref we already know gets
	// its incoming Elko noid rewritten to the saved client noid before
	// being stored. Refs that are NOT in this map (new objects that
	// appeared after the snapshot was taken) keep Elko's assignment.
	savedRefToNoid map[string]uint8

	// restoreElkoToSaved maps Elko's fresh noid → the saved client noid
	// for refs that already existed before the tableflip. Populated as
	// the post-restore make storm rewrites noids; consulted for nested
	// noid fields on later messages in the same burst (e.g. an avatar
	// arriving with SittingIn pointing at a seat noid we already saw).
	restoreElkoToSaved map[uint8]uint8

	// snapshotReq is used by SnapshotAll to request a snapshot at a
	// clean frame boundary. The SIGHUP handler sends a response channel;
	// the reader goroutine creates the snapshot and sends it back, then
	// pauses until the process exits. This avoids the data race of
	// peeking into bufio.Reader while the reader goroutine is active.
	snapshotReq chan chan *SessionSnapshot
}

func (c *ClientSession) initializeState(replySeq uint8) {
	c.contentsVector = NewContentsVector(c, &replySeq, nil, nil, nil)
	c.objects = make(map[uint8]*ElkoMessage)
	c.objectNoidOrder = make([]uint8, 0)
	c.RefToNoid = make(map[string]uint8)
	c.waitingForAvatar = true
	c.waitingForAvatarContents = false
	c.otherContents = make([]*ElkoMessage, 0)
	c.otherNoid = nil
	c.replySeq = replySeq
}

// TableKey is the key under which the bridge tracks this session in
// its Sessions map. It used to also be the basis for log line prefixes
// — that role has moved to c.log, which carries ip/session_id/avatar
// as zerolog structured fields and is bound at session-creation time
// (re-derived once the avatar arrives via bindAvatar).
func (c *ClientSession) TableKey() string {
	return c.clientConn.RemoteAddr().String()
}

// bindAvatar re-derives the session logger to include the avatar name
// as a sticky structured field, and tags the session span with the same
// avatar attribute so traces in Tempo can be filtered by player.
// Called from the make handler the first time the user's own avatar
// arrives in a region (UserName is set at the same time). Subsequent
// log lines from any goroutine using c.log will have avatar=<name>
// attached.
func (c *ClientSession) bindAvatar(name string) {
	lc := log.With().
		Str("ip", c.RealClientAddr()).
		Str("session_id", c.sessionID).
		Str("avatar", name)
	if c.realClientAddr != "" {
		lc = lc.Str("proxy_peer", c.TableKey())
	}
	c.log = lc.Logger()
	if c.span != nil {
		c.span.SetAttributes(observability.AvatarAttr(name))
	}
}

func (c *ClientSession) closeChannels() {
	c.closeMutex.Lock()
	defer c.closeMutex.Unlock()
	if !c.doneClosed {
		close(c.done)
		c.doneClosed = true
	}
	if !c.elkoDoneClosed {
		close(c.elkoDone)
		c.elkoDoneClosed = true
	}
}

// elkoConnState returns the current Elko connection's generation, along with
// the context (and its cancel) that ends when its elkoWriter stops. The
// context is created on demand for connections not made by connectToElko
// (sessions restored after a tableflip).
func (c *ClientSession) elkoConnState() (uint64, context.Context, context.CancelFunc) {
	c.closeMutex.Lock()
	defer c.closeMutex.Unlock()
	if c.elkoConnCtx == nil {
		c.elkoConnCtx, c.elkoConnCancel = context.WithCancel(context.Background())
	}
	return c.elkoConnGen, c.elkoConnCtx, c.elkoConnCancel
}

// noteElkoRegionEntered marks the current Elko connection as healthy: Elko has
// placed our avatar in a region. Caller holds stateMu.
func (c *ClientSession) noteElkoRegionEntered() {
	c.elkoUnprovenReconnects = 0
	c.elkoRecoverRegion = ""
}

func (c *ClientSession) elkoReader(ready chan<- struct{}) {
	defer c.elkoWg.Done()
	defer c.wg.Done()
	// Read before signalling ready: the launcher waits for that signal, so
	// this is certain to be our own connection's generation.
	connGen, _, _ := c.elkoConnState()
	reader := bufio.NewReader(c.elkoConn)
	tp := textproto.NewReader(reader)
	if ready != nil {
		ready <- struct{}{}
	}
	for {
		nextLine, err := tp.ReadLineBytes()
		// Cheap one-shot teardown probe shared by the read-error
		// branch, the parse-error branch, and the dispatch branch
		// below. Using c.doneClosed (set under closeMutex by Close())
		// lets us distinguish a real error from one that's just kernel-
		// buffered Elko data draining after the client has gone away.
		c.closeMutex.Lock()
		closing := c.doneClosed
		forcedExit := c.elkoForcedExit
		c.closeMutex.Unlock()
		if err != nil {
			if closing {
				c.log.Debug().Err(err).Msg("Elko reader exiting (teardown)")
				return
			}
			// Elko forced this session out (handleElkoMessageJson saw an
			// `exit` op and is tearing us down). The EOF here is expected;
			// do NOT silent-reconnect or we'd re-enter the bad context.
			if forcedExit {
				c.log.Debug().Err(err).Msg("Elko reader exiting (forced exit)")
				return
			}
			// Unplanned elko-side disconnect. The common cause is NOT
			// elko actually dying — it's habiproxy cycling the
			// bridge-side TCP after elko closed the server-side
			// following a normal changeContext (pushserver/habiproxy/
			// session.js:251 disconnectProxy fires after elko sends
			// changeContext, ~ms before the next entercontext could
			// reach it). Silently returning here leaves the next
			// elkoWriter write to fail against the dead conn, the
			// entercontext for the new region never reaches elko, and
			// the client sits forever in an infinite region transfer
			// (issue #505).
			//
			// Schedule a silent reconnect to habiproxy on a fresh
			// goroutine; if it succeeds we resume operations on the
			// existing client TCP and the region transit completes
			// normally. If the reconnect cycle gives up (true
			// container outage), the recovery path tears the bot's
			// session down so HabiBot's reconnect-with-backoff loop
			// kicks in cleanly.
			c.log.Warn().Err(err).Msg("Elko-side disconnect; attempting silent reconnect")
			go c.recoverElkoConnection(connGen)
			return
		}
		if len(nextLine) == 0 {
			continue
		}
		// Drain quietly during teardown — these are messages that were
		// in-flight from Elko before we closed our end of the pipe and
		// would otherwise produce noisy parse / dispatch / synthesized-
		// op write errors against a dead client and dead Elko socket.
		if closing {
			continue
		}
		if c.log.Trace().Enabled() {
			c.log.Trace().Msgf("<-ELKO: %s", string(nextLine))
		}
		elkoMsg := &ElkoMessage{}
		err = json.Unmarshal(nextLine, elkoMsg)
		if err != nil {
			c.log.Error().Err(err).Str("raw", string(nextLine)).Msg("Error parsing Elko message")
			continue
		}
		observability.IncMessagesIn(c.ctx, observability.PeerAttr("elko"))
		if c.jsonPassthrough {
			c.handleElkoMessageJson(nextLine, elkoMsg)
			continue
		}
		c.handleElkoMessage(elkoMsg)
	}
}

func (c *ClientSession) elkoWriter(ready chan<- struct{}) {
	defer c.elkoWg.Done()
	defer c.wg.Done()
	connGen, connCtx, connCancel := c.elkoConnState()
	// Release anyone waiting on this writer (see sendRawToElkoLocked).
	defer connCancel()
	if ready != nil {
		ready <- struct{}{}
	}
	for {
		select {
		case outbound := <-c.elkoSendChan:
			if outbound.connGen != 0 && outbound.connGen != connGen {
				// Unsent entercontext from an earlier recovery pass; the
				// current pass sends its own.
				continue
			}
			// Per-message child span. Ends immediately after the write
			// completes — we don't try to correlate with the reply at the
			// moment because the Elko reply path is broadcast/private/reply
			// from elkoReader, which would require cross-goroutine span
			// state. Latency of the write itself is captured in the span
			// duration plus the bridge_v2.elko.round_trip.seconds histogram
			// recorded inline.
			msg := outbound.msg
			op := ""
			if msg != nil && msg.Op != nil {
				op = *msg.Op
			}
			sendCtx, span := observability.Tracer.Start(
				c.ctx, "elko.send",
				trace.WithAttributes(observability.OpAttr(op)),
			)
			start := time.Now()
			var msgBytes []byte
			var err error
			if outbound.rawJSON != nil {
				msgBytes = append(msgBytes, outbound.rawJSON...)
			} else {
				msgBytes, err = json.Marshal(msg)
				if err != nil {
					c.log.Error().Err(err).Interface("msg", msg).Msg("Error marshalling Elko message")
					span.RecordError(err)
					span.End()
					if outbound.writeDone != nil {
						outbound.writeDone <- err
					}
					continue
				}
			}
			if c.log.Trace().Enabled() {
				c.log.Trace().Msgf("->ELKO: %s", string(msgBytes))
			}
			msgBytes = append(msgBytes, ElkoMsgTerminator...)
			_, err = c.elkoConn.Write(msgBytes)
			if outbound.writeDone != nil {
				outbound.writeDone <- err
			}
			if err != nil {
				// Same teardown-vs-recover decision as elkoReader: most
				// "Write failed" events here are habiproxy already
				// having closed our bridge-side TCP after a
				// changeContext cycle. Drop into the silent reconnect
				// path so the post-recovery enterContext gets re-sent
				// rather than dropped. The closing probe keeps planned
				// teardown silent (Close() flips doneClosed first).
				c.closeMutex.Lock()
				closing := c.doneClosed
				c.closeMutex.Unlock()
				if !closing {
					c.log.Warn().Err(err).Str("raw", string(msgBytes)).Msg("Elko write failed; attempting silent reconnect")
					go c.recoverElkoConnection(connGen)
				} else {
					c.log.Debug().Err(err).Msg("Elko writer exiting after write error (teardown)")
				}
				span.RecordError(err)
				span.End()
				return
			}
			observability.IncMessagesOut(sendCtx, observability.PeerAttr("elko"))
			observability.RecordElkoRoundTrip(sendCtx, time.Since(start).Seconds(),
				observability.OpAttr(op))
			span.End()
		case <-connCtx.Done():
			return
		case <-c.elkoDone:
			return
		case <-c.done:
			return
		}
	}
}

func (c *ClientSession) sendDiagnosticMessage(text string, noid *uint8) error {
	targetNoid := REGION_NOID
	if noid != nil {
		targetNoid = *noid
	}
	msg := NewHabBuf(
		true,
		true,
		PHANTOM_REQUEST,
		REGION_NOID,
		ServerOps["OBJECTSPEAK_$"].Reqno,
	)
	msg.AddInt(targetNoid)
	msg.AddString(text)
	return c.SendBuf(msg, false)
}

func (c *ClientSession) handleElkoMessage(msg *ElkoMessage) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	if *msg.To == "session" {
		if *msg.Op == "exit" {
			whyCode := ""
			if msg.WhyCode != nil {
				whyCode = *msg.WhyCode
			}
			why := ""
			if msg.Why != nil {
				why = *msg.Why
			}
			reason := fmt.Sprintf("Server forced exit [%s] %s", whyCode, why)
			if c.avatarNoid != nil {
				err := c.sendDiagnosticMessage(reason, c.avatarNoid)
				if err != nil {
					c.log.Error().Err(err).Msg("Could not send diagnostic message")
				}
			}
			c.log.Warn().Msg(reason)
			go c.Close()
			return
		}
	}

	if *msg.Op == "make" && msg.You != nil && *msg.You {
		// This connection's avatar has arrived - we have a Habitat session!
		c.noteElkoRegionEntered()
		name := msg.Obj.Name
		mod := msg.Obj.Mods[0]

		c.log.Debug().Str("name", name).Msg("Avatar arrived")
		c.bindAvatar(name)

		c.UserName = name
		c.Online = true
		splitTo := strings.Split(*msg.To, "-")
		c.regionRef = fmt.Sprintf("%s-%s", splitTo[0], splitTo[1])
		splitObjRef := strings.Split(msg.Obj.Ref, "-")
		c.userRef = fmt.Sprintf("%s-%s", splitObjRef[0], splitObjRef[1])

		// One live session per user. A second login for the same avatar (new window, the
		// docent "Full Screen" navigation, a reconnect) must supersede the old one — otherwise
		// the previous connection lingers with an avatar in the region and elko accumulates
		// duplicate user-<name>-<NNNN> session clones. The newest arrival wins; force-close any
		// prior session for this userRef. Runs in its own goroutine so it can take other
		// sessions' locks without deadlocking against the stateMu we hold here (arg evaluated
		// now, under the lock, so the userRef read is race-free).
		go c.bridge.closeOtherSessionsForUser(c, c.userRef)

		c.presenceHidden = modIsHiddenAvatar(mod)
		c.notePresenceArrivalLocked()

		// Elko sends the session user's avatar with noid=256 (UNASSIGNED_NOID);
		// if so, map it to the ghost noid so the client has a valid uint8 to
		// reference. Matches Habitat2ElkoBridge.js ContentsVector.send logic
		// where av.amAGhost ? 255 : av.noid is substituted into the region
		// descriptor at position 4.
		if mod.Noid == nil {
			zero := uint8(0)
			c.avatarNoid = &zero
		} else if *mod.Noid == UNASSIGNED_NOID {
			g := GHOST_NOID
			c.avatarNoid = &g
		} else {
			n := uint8(*mod.Noid)
			c.avatarNoid = &n
		}
		c.waitingForAvatarContents = true

		// Arriving AS a ghost (incl. auto-ghost into a full region: elko sends our avatar with
		// noid 256 → GHOST_NOID above): a ghost skips the I_AM_HERE→APPEARING_$ handshake, so our
		// own APPEARING_$ clear never fires. Clear the transit latch now (userRef is set above),
		// or it goes stale and a later in-region deghost is wrongly held invisible.
		if modIsGhost(mod) {
			c.bridge.transit.clear(c.userRef)
		}
	}

	if msg.Type == "changeContext" {
		// Save for MESSAGE_DESCRIBE to deal with later.
		// Nil-safe deref: Elko can omit either field when it didn't
		// set them (the JSON decoder leaves the matching pointer nil).
		// Previously these were `*msg.Context` / `*msg.Immediate`,
		// which would panic the entire bridge process — and a panic in
		// elkoReader takes down EVERY connected client, not just the
		// one whose message was malformed.
		c.nextRegion = str(msg.Context)
		// Don't cycle the bridge↔habiproxy TCP. Habiproxy now cycles
		// only its own server-side socket on changeContext (see
		// pushserver/habiproxy/session.js cycleServerSide), so the
		// bridge's elko-facing socket can persist across region
		// transitions for binary clients too — matching the JSON-
		// passthrough path's behavior. When immediate=true, just enter
		// the new context on the existing socket; habiproxy lazily
		// opens a fresh elko TCP and forwards the entercontext to a
		// fresh elko UserActor that accepts it cleanly.
		// When immediate=false (the typical NEWREGION-driven case), wait
		// for the C64's MESSAGE_DESCRIBE to trigger enterContext from
		// the binary handleClientMessage path; same outcome.
		if boolor(msg.Immediate, false) {
			c.enterContext(c.nextRegion)
		}
		return
	}

	if *msg.Op == "ready" {
		if c.waitingForAvatarContents {
			c.waitingForAvatar = false
			c.waitingForAvatarContents = false
			// Iterate in numerical noid order, not insertion order. The
			// legacy Node bridge walks `client.state.objects[i]` with
			// i=0..max, which gives a deterministic ascending-noid
			// sequence (Habitat2ElkoBridge.js:1317). bridge_v2 used to
			// walk c.objectNoidOrder (Elko make order) which on login
			// places the Avatar (noid 13) BEFORE its pocket items
			// (noids 8-12), because Elko makes the avatar first and
			// then pours its inventory in afterward. That ordering
			// difference ripples into NoidClassList and state-bundle
			// layout on the wire, and something in the C64 client
			// behaves differently when the avatar isn't the last
			// Avatar-class entry in the region list — we've observed
			// me_noid ending up as the first in-pocket noid rather
			// than the actual avatar noid. Matching the legacy sort
			// restores the expected behavior.
			sortedNoids := make([]uint8, 0, len(c.objects))
			for noid := range c.objects {
				sortedNoids = append(sortedNoids, noid)
			}
			sort.Slice(sortedNoids, func(i, j int) bool {
				return sortedNoids[i] < sortedNoids[j]
			})
			for _, noid := range sortedNoids {
				obj := c.objects[noid]
				if obj != nil {
					c.contentsVector.Add(obj)
				}
			}
			c.log.Debug().
				Str("user_ref", c.userRef).
				Str("region_ref", c.regionRef).
				Msg("Avatar known and placed in region")
			// Tableflip restore: the client already has a CONTENTS vector
			// from the parent process. We rebuilt c.objects / c.RefToNoid
			// from Elko's fresh make storm (with noids rewritten back to
			// the saved client noids in unpackHabitatObject), so the
			// bridge's internal view matches what the client believes —
			// but we MUST NOT send a second CONTENTS or the C64 will
			// overlay two inconsistent noid maps on top of each other
			// (issue #499). Suppress the Send, clear the restore flags,
			// and resume normal Elko-noid-equals-client-noid operation.
			if c.restoredSession {
				c.log.Info().
					Str("region_ref", c.regionRef).
					Int("objects", len(c.objects)).
					Int("rewrites", len(c.restoreElkoToSaved)).
					Msg("Restore: suppressing post-tableflip CONTENTS send; client already has it")
				c.restoredSession = false
				c.savedRefToNoid = nil
				c.restoreElkoToSaved = nil
				c.contentsVector = NewContentsVector(c, nil, nil, nil, nil)
				return
			}
			err := c.contentsVector.Send()
			if err != nil {
				c.log.Error().Err(err).Msg("Could not send contents vector")
				return
			}
			// May be used by HEREIS/makes after region arrival
			c.contentsVector = NewContentsVector(c, nil, nil, nil, nil)
			return
		}

		if c.otherNoid != nil {
			// Other avatar needs to go out as one package. The legacy
			// bridge compared otherNoid against UNASSIGNED_NOID (256) to
			// skip ghosted connections; in bridge_v2 otherNoid is a
			// *uint8 that's been narrowed at assignment time, so the
			// equivalent "noid isn't unassigned" check is non-zero.
			if *c.otherNoid != 0 {
				for _, elkoMsg := range c.otherContents {
					if elkoMsg != nil {
						c.contentsVector.Add(elkoMsg)
					}
				}
				// Suppress client send for ghosted avatar-connections.
				err := c.contentsVector.Send()
				if err != nil {
					c.log.Error().Err(err).Msg("Could not send contents vector, bailing")
					go c.Close()
					return
				}
				c.otherContents = []*ElkoMessage{}
				otherNoid := uint8(0)
				c.otherNoid = &otherNoid
				c.otherRef = ""
				c.contentsVector = NewContentsVector(c, nil, nil, nil, nil)
				return
			}
			// Eat this, since Elko thinks the region's done and the avatar will arrive later
			// Habitat wants the user's avatar as part of the contents vector.
			return
		}
	}

	//  NEXT UP, TRANSFORM ANY LOGIC

	/* Mapping change region (choosing a canonical direction) to change context
	   is awkward. Habitat wants to send a NEWREGION command and a canonical
	   compass direction. Elko wants to respond to the request with permission
	   to set the user's context to the credentials it supplies, in effect telling
	   the client to "Ask me again to connect to such-and-such-a-place with these
	   credentials."

	   I simply am having the bridge do the extra round trip on behalf of the
	   Habitat Client.
	*/

	if *msg.Op == "" && msg.Type == "" {
		c.log.Warn().Interface("msg", msg).Msg("Badly formatted server message! Ignored")
		return
	}

	if *msg.Op == "delete" {
		if target, found := c.RefToNoid[*msg.To]; found {
			err := c.removeNoid(target)
			if err != nil {
				c.log.Error().Err(err).Uint8("noid", target).Msg("Could not remove noid")
			}
		}
		return
	}

	if *msg.Op == "make" {
		mod := msg.Obj.Mods[0]
		err := c.unpackHabitatObject(msg, *msg.To)
		if err != nil {
			c.log.Error().Err(err).Msg("Could not unpack Habitat object")
			return
		}
		if msg.className == "Avatar" {
			// Catch-up interlock: hold the make INVISIBLE iff this avatar is currently
			// transiting (global latch) — covers our own avatar entering and any neighbor
			// arriving. A deghost (CORPORATE) isn't transiting, so it stays visible. The C64
			// re-encodes the make from this mod downstream, so mutating gr_state here is enough.
			if c.bridge.transit.isTransiting(msg.Obj.Ref) {
				holdAvatarMod(mod)
			}
			// msg.You is *bool and may be absent from Elko messages for
			// re-make events such as corporate/discorporate, where the
			// server sends a fresh Avatar "make" without re-asserting
			// the "you" marker. Treat missing-or-false as "not me"
			// — matches the legacy bridge's `msg.you` truthiness check.
			isSelf := msg.You != nil && *msg.You
			if !isSelf {
				if mod.SittingIn == nil {
					msg.container = 0
				} else {
					// Pretends this avatar is contained by the seat.
					msg.container = *mod.SittingIn
					mod.Y = mod.SittingSlot
					mod.Activity = mod.SittingAction
					mod.Action = mod.SittingAction
				}
			}
			if !isSelf && !c.waitingForAvatar {
				// Async avatar arrival wants to bunch up contents.
				// msg.Noid is nil here when the arriving avatar is a
				// ghost: unpackHabitatObject early-returns on
				// UNASSIGNED_NOID (256) without populating o.Noid. The
				// downstream "ready" handler distinguishes
				// ghost-vs-real by *c.otherNoid == 0, so we must store
				// a non-nil zero sentinel rather than nil — otherwise
				// every subsequent make for that ghost's pocket items
				// (default head, tokens, etc.) skips the otherNoid
				// branch, falls through to the HEREIS path, and
				// dereferences a nil msg.Noid.
				if msg.Noid != nil {
					c.otherNoid = msg.Noid
				} else {
					ghostSentinel := uint8(0)
					c.otherNoid = &ghostSentinel
				}
				c.otherRef = msg.ref
				c.otherContents = append(c.otherContents, msg)
				hereIs := uint8(HEREIS)
				c.contentsVector = NewContentsVector(c, &PHANTOM_REQUEST, &REGION_NOID, msg.To, &hereIs)
				return
			}
		}
		if c.waitingForAvatar {
			if msg.You != nil {
				c.ref = msg.ref
				c.regionRef = *msg.To
				c.Avatar = mod
				c.waitingForAvatarContents = true
				// The next "ready" will build the full contents vector and send it to the client.
			}
			return
		}
		if c.otherNoid != nil {
			// Keep building other's content list.
			msg.container = *c.otherNoid
			// This will get sent on "ready"
			c.otherContents = append(c.otherContents, msg)
			return
		}
		// Otherwise this is a simple object that can be sent out one thing at a time.
		if c.log.Debug().Enabled() {
			c.log.Debug().Interface("msg", msg).Msg("make -> HEREIS")
		}
		buf := NewHabBuf(
			true,
			true,
			PHANTOM_REQUEST,
			REGION_NOID,
			uint8(HEREIS),
		)
		buf.AddInt(*msg.Noid)
		buf.AddInt(msg.classNumber)
		buf.AddInt(0)
		EncodeElkoModState(mod, msg.container, buf)
		buf.AddInt(0)
		err = c.SendBuf(buf, true)
		if err != nil {
			c.log.Error().Err(err).Msg("Could not send HabBuf to client during HEREIS")
		}
		return
	}
	// End of Special Cases - parse the reply/broadcast/neighbor/private message as a object-command.
	c.encodeAndSendClientMessage(msg)
}

func (c *ClientSession) encodeAndSendClientMessage(msg *ElkoMessage) {
	split := false
	if msg.Type == "reply" {
		buf := NewHabBuf(true, true, c.replySeq, *msg.Noid, *msg.Filler)
		if c.replyEncoder != nil {
			split = c.replyEncoder(msg, buf, c)
		}
		err := c.SendBuf(buf, split)
		if err != nil {
			c.log.Error().Err(err).Msg("Could not send HabBuf to client during encode/send")
		}
		return
	}
	if serverOp, found := ServerOps[*msg.Op]; found {
		msg.reqno = serverOp.Reqno
		msg.toClient = serverOp.ToClient
		buf := NewHabBuf(true, true, PHANTOM_REQUEST, *msg.Noid, msg.reqno)
		if msg.toClient != nil {
			split = msg.toClient(msg, buf, c)
		}
		err := c.SendBuf(buf, split)
		if err != nil {
			c.log.Error().Err(err).Msg("Could not send HabBuf to client during encode/send")
		}
	} else {
		c.log.Warn().Interface("msg", msg).Msg("Message from server headed to binary client not converted")
	}
}

func (c *ClientSession) unpackHabitatObject(o *ElkoMessage, containerRef string) error {
	mod := o.Obj.Mods[0]
	o.mod = mod
	o.ref = o.Obj.Ref
	o.className = *mod.Type
	o.classNumber = 0
	if classNumber, found := ClassNameToId[*mod.Type]; found {
		o.classNumber = classNumber
	}

	// Ghost Hack, mirroring Habitat2ElkoBridge.js:559-561 —
	// Elko uses noid=256 (UNASSIGNED_NOID) as a sentinel for the
	// session user's own Avatar/Head/Paper/Tokens. Those objects are
	// silently skipped from the session's object table here; the
	// downstream ContentsVector.Send path rewrites the 256 in the
	// container descriptor to the player's real avatar noid (255 if
	// ghost, else av.noid).
	if mod.Noid != nil && *mod.Noid == UNASSIGNED_NOID {
		return nil
	}

	if mod.Noid == nil {
		zeroVal := uint8(0)
		o.Noid = &zeroVal
	} else {
		// mod.Noid is *uint16 but we've already filtered UNASSIGNED_NOID,
		// so the remaining values fit in uint8.
		localNoid := uint8(*mod.Noid)
		o.Noid = &localNoid
	}

	// Post-tableflip noid reconciliation. The client (C64) still holds
	// the noid assignments that the PARENT process committed via its
	// CONTENTS vector; Elko, on its fresh TCP, re-allocates noids
	// independently for the same refs. If we let Elko's fresh noids
	// flow into c.objects / c.RefToNoid, every subsequent client→Elko
	// verb arrives with a noid the bridge can't resolve. So during the
	// restore window: for any ref we already know about, rewrite the
	// incoming noid (on both o.Noid AND mod.Noid, plus the bookkeeping
	// translation map for nested fields like SittingIn) back to the
	// saved client noid before any downstream code stores it.
	if c.restoredSession && o.Noid != nil {
		if savedNoid, found := c.savedRefToNoid[o.ref]; found && savedNoid != *o.Noid {
			elkoNoid := *o.Noid
			c.log.Debug().
				Str("ref", o.ref).
				Uint8("elko_noid", elkoNoid).
				Uint8("saved_noid", savedNoid).
				Msg("Restore: rewriting elko noid to saved client noid")
			c.restoreElkoToSaved[elkoNoid] = savedNoid
			*o.Noid = savedNoid
			elkoNoid16 := uint16(savedNoid)
			mod.Noid = &elkoNoid16
		}
		// Nested noid references that elko_state_encoders.go writes raw
		// from state.* (rather than through container or RefToNoid) and
		// PROTOCOL.md documents as object NOIDs. Each one points at
		// another object in the same region; if THAT object's noid
		// shifted across the tableflip, the C64 will look at a noid
		// (e.g. SittingIn=42 from elko's view) that doesn't match its
		// own table (e.g. 37 from the saved CONTENTS). Translate via
		// restoreElkoToSaved if we've already seen the target ref's
		// make this restore burst.
		//
		// SittingIn  — Avatar — seat the avatar is currently sitting on
		// Restrainer — Avatar — restraining object NOID (handcuffs etc;
		//              dormant today but reserved in the wire format)
		// Wisher     — Magic_lamp — avatar noid mid-wish; UNASSIGNED_NOID
		//              when no wish is in flight, but switches to a real
		//              avatar noid via Magic_lamp.java's wisher = avatar.noid
		rewriteNestedNoid := func(field **uint8) {
			if field == nil || *field == nil {
				return
			}
			if saved, found := c.restoreElkoToSaved[**field]; found && saved != **field {
				newVal := saved
				*field = &newVal
			}
		}
		// Wisher is *uint16 (it can be UNASSIGNED_NOID = 256 when no wish is in flight).
		// Only real avatar noids (0–255) are remappable; skip the 256 sentinel.
		rewriteNestedNoid16 := func(field **uint16) {
			if field == nil || *field == nil || **field > 255 {
				return
			}
			if saved, found := c.restoreElkoToSaved[uint8(**field)]; found && saved != uint8(**field) {
				newVal := uint16(saved)
				*field = &newVal
			}
		}
		rewriteNestedNoid(&mod.SittingIn)
		rewriteNestedNoid(&mod.Restrainer)
		rewriteNestedNoid16(&mod.Wisher)
	}

	if clientMessages, found := ObjectClientMessages[*mod.Type]; found {
		o.clientMessages = clientMessages
		o.container = 0
		if containerNoid, found := c.RefToNoid[containerRef]; found {
			o.container = containerNoid
		}
		c.objects[*o.Noid] = o
		c.objectNoidOrder = append(c.objectNoidOrder, *o.Noid)
		c.RefToNoid[o.ref] = *o.Noid
		return nil
	}
	return fmt.Errorf("attempted to instantiate class %s which is not supported",
		o.className)
}

func (c *ClientSession) removeNoid(noid uint8) error {
	obj := c.objects[noid]

	// Snapshot direct children before mutating any maps. When an avatar
	// walks out of the region carrying inventory (e.g. a spray bottle in
	// their pocket), Elko broadcasts `delete` only for the avatar's ref,
	// not for each contained item — so without a recursive sweep the
	// pocket items linger in c.objects with a container noid that no
	// longer exists, and the C64 client renders them as orphans floating
	// in mid-air at the avatar's last position. The stranded objects can
	// also wedge the path-finder, locking the client on the next GO.
	var children []uint8
	for childNoid, childObj := range c.objects {
		if childNoid == noid {
			continue
		}
		if childObj != nil && childObj.container == noid {
			children = append(children, childNoid)
		}
	}

	buf := NewHabBuf(true, true, PHANTOM_REQUEST, REGION_NOID, uint8(GOAWAY))
	buf.AddInt(noid)
	if err := c.SendBuf(buf, false); err != nil {
		return err
	}
	if obj != nil && obj.Obj != nil {
		delete(c.RefToNoid, obj.Obj.Ref)
	}
	delete(c.objects, noid)
	for i, curNoid := range c.objectNoidOrder {
		if curNoid == noid {
			c.objectNoidOrder = append(c.objectNoidOrder[:i], c.objectNoidOrder[i+1:]...)
			break
		}
	}

	for _, childNoid := range children {
		if err := c.removeNoid(childNoid); err != nil {
			return err
		}
	}
	return nil
}

// handItem returns the tracked object currently in the given avatar's
// hand (container == avatarNoid, slot == AVATAR_HAND), or nil when
// nothing is tracked there.
func (c *ClientSession) handItem(avatarNoid uint8) *ElkoMessage {
	for _, obj := range c.objects {
		if obj != nil && obj.container == avatarNoid &&
			obj.mod != nil && obj.mod.Y != nil && *obj.mod.Y == AVATAR_HAND {
			return obj
		}
	}
	return nil
}

// noteContainerChange records that a tracked object now lives in
// `container` at slot/position `y`. Every server broadcast or reply
// that moves an object between containers must be mirrored here:
// removeNoid's recursive sweep trusts this map to decide what leaves
// the region with a departing avatar, and a stale entry makes it
// GOAWAY an object the C64 can still legitimately receive asyncs for
// — which the C64 treats as fatal heap corruption (error #11,
// missing_object). Y is a region coordinate when container is the
// region, a slot index otherwise — same convention as the C64 heap.
func (c *ClientSession) noteContainerChange(item *ElkoMessage, container, y uint8) {
	if item == nil {
		return
	}
	item.container = container
	if item.mod != nil {
		slot := y
		item.mod.Y = &slot
	}
}

// setFirstConnection sets mods.0.firstConnection = true on the user
// document. Called from ensureUserCreated for returning users.
//
// History (2026-05-05): we tried twice to flip this to false on the
// theory that "the field name says first connection, returning users
// aren't on their first" — both times the change was suspected of
// breaking C64 login. The first attempt's actual root cause turned
// out to be a wedged elko context, but on the second attempt the
// behavior was suspect enough that we backed off again. Until we
// understand what elko-side init paths assume firstConnection=true,
// keep writing true to match the legacy bridge.
//
// Known cosmetic side-effect of writing true: elko's
// Region.noteUserArrival's firstConnection-only branch fires on
// every reconnect for returning users (MOTD + "X has arrived"
// broadcast). For sage that means the announcement on every region
// transit, which is annoying but harmless. Address that with a
// targeted change in the elko-side handler if it bothers anyone.
func (c *ClientSession) setFirstConnection() error {
	// Targeted update rather than a whole-document round-trip through
	// HabitatMod, which would strip every Elko @JSONMethod parameter
	// the Go struct doesn't know about (restricted, lastConnectedDay,
	// from_orientation, magic_data[1..5], etc.).
	return c.patchHabitatMod(c.userRef, bson.M{
		"mods.0.firstConnection": true,
	})
}

// upsertHabitatObj writes a full HabitatObject to mongo (creating it if
// it doesn't exist). Use this ONLY for freshly-constructed objects where
// the Go struct IS the authoritative state (e.g. ensureUserCreated's new
// user, addDefaultHead's new head). For updates to existing objects —
// anything read from mongo first and then modified — use patchHabitatMod
// with dotted-path updates instead. Whole-doc $set on an existing object
// clobbers every field the Go HabitatMod struct doesn't model, which
// silently strips Elko-side state across sessions.
func (c *ClientSession) upsertHabitatObj(obj *HabitatObject) (err error) {
	_, err = c.bridge.MongoCollection.UpdateOne(
		c.bridge.mongoCtx,
		bson.M{"ref": obj.Ref},
		bson.M{"$set": obj},
		options.Update().SetUpsert(true),
	)
	return
}

// patchHabitatMod applies a targeted `$set` update to an existing object,
// preserving all fields the Go HabitatMod struct doesn't model. Keys in
// the updates map must be full mongo paths (e.g. "mods.0.firstConnection",
// "mods.0.turf"). Does NOT upsert — if the ref isn't in mongo, no doc is
// created (callers that might race with creation should check existence
// first via findHabitatObj).
func (c *ClientSession) patchHabitatMod(ref string, updates bson.M) error {
	if len(updates) == 0 {
		return nil
	}
	_, err := c.bridge.MongoCollection.UpdateOne(
		c.bridge.mongoCtx,
		bson.M{"ref": ref},
		bson.M{"$set": updates},
	)
	return err
}

func (c *ClientSession) addHead(userRef string, fullName string, style uint8, orientation uint8) (err error) {
	headRef := fmt.Sprintf("item-head.%d", rand.Int63())
	_, err = c.bridge.MongoCollection.InsertOne(
		c.bridge.mongoCtx,
		&HabitatObject{
			Ref:  headRef,
			Type: "item",
			Name: fmt.Sprintf("Default head for %s", fullName),
			In:   userRef,
			Mods: []*HabitatMod{
				{
					Type:        StringP("Head"),
					Y:           Uint8P(6),
					Style:       Uint8P(style),
					Orientation: Uint8P(orientation),
				},
			},
		},
	)
	return
}

func (c *ClientSession) addDefaultHead(userRef string, fullName string) (err error) {
	return c.addHead(userRef, fullName, uint8(rand.Intn(220)), uint8(rand.Intn(3)*8))
}

func (c *ClientSession) addPaperPrime(userRef string, fullName string) (err error) {
	paperRef := fmt.Sprintf("item-paper.%d", rand.Int63())
	_, err = c.bridge.MongoCollection.InsertOne(
		c.bridge.mongoCtx,
		&HabitatObject{
			Ref:  paperRef,
			Type: "item",
			Name: fmt.Sprintf("Paper for %s", fullName),
			In:   userRef,
			Mods: []*HabitatMod{
				{
					Type:        StringP("Paper"),
					Y:           Uint8P(4),
					Orientation: Uint8P(16),
				},
			},
		},
	)
	return
}

func (c *ClientSession) addDefaultTokens(userRef string, fullName string) (err error) {
	tokenRef := fmt.Sprintf("item-tokens.%d", rand.Int63())
	_, err = c.bridge.MongoCollection.InsertOne(
		c.bridge.mongoCtx,
		&HabitatObject{
			Ref:  tokenRef,
			Type: "item",
			Name: fmt.Sprintf("Money for %s", fullName),
			In:   userRef,
			Mods: []*HabitatMod{
				{
					Type:    StringP("Tokens"),
					Y:       Uint8P(0),
					DenomLo: Uint8P(0),
					DenomHi: Uint8P(4),
				},
			},
		},
	)
	return
}

// notePresenceArrivalLocked fires the presence connect hook, once per session, from the
// first `make you:true` (the login arrival) on either protocol path. Requires stateMu held
// (both call sites hold it); the login facts are captured under the lock and the decision +
// Discord post run on their own goroutine (noteConnect takes sessionsMutex and other
// sessions' stateMu — never nest those under ours).
func (c *ClientSession) notePresenceArrivalLocked() {
	if c.presenceAnnounced || c.userRef == "" || c.bridge == nil || c.bridge.presence == nil {
		return
	}
	c.presenceAnnounced = true
	info := presenceConnect{
		session:   c,
		userRef:   c.userRef,
		name:      c.UserName,
		regionRef: c.regionRef,
		newUser:   c.presenceNewUser,
		json:      c.jsonPassthrough,
		ip:        c.RealClientAddr(),
		hidden:    c.presenceHidden,
	}
	if c.user != nil && len(c.user.Mods) > 0 && c.user.Mods[0].Turf != nil {
		info.turfRef = *c.user.Mods[0].Turf
	}
	go c.bridge.presence.noteConnect(info)
}

// noteOracleAskLocked captures an ASK/WISH aimed at an object and hands it to the Discord
// oracle-requests relay. Requires stateMu held (session identity + region are read here);
// the Mongo class lookup and post run on their own goroutine.
func (c *ClientSession) noteOracleAskLocked(verb string, targetRef string, text string) {
	if c.bridge == nil || c.bridge.oracle == nil || c.userRef == "" {
		return
	}
	ask := oracleAsk{
		userRef:   c.userRef,
		name:      c.UserName,
		regionRef: c.regionRef,
		targetRef: targetRef,
		verb:      verb,
		text:      text,
	}
	go c.bridge.oracle.relay(ask)
}

func (c *ClientSession) findHabitatObj(ref string) (*HabitatObject, error) {
	cur, err := c.bridge.MongoCollection.
		Find(c.bridge.mongoCtx, bson.M{"ref": ref})
	if err != nil {
		return nil, err
	}
	defer cur.Close(c.bridge.mongoCtx)
	if cur.Next(c.bridge.mongoCtx) {
		obj := &HabitatObject{}
		err := cur.Decode(obj)
		if c.log.Debug().Enabled() {
			ev := c.log.Debug().Str("ref", ref).Interface("obj", obj)
			if err != nil {
				ev = ev.Err(err)
			}
			ev.Msg("Found HabitatObject")
		}
		return obj, err
	}
	return nil, nil
}

func (c *ClientSession) ensureTurfAssigned(userRef string) (err error) {
	user, err := c.findHabitatObj(userRef)
	if err != nil {
		return
	}
	if user.HasTurf() {
		c.log.Debug().
			Str("user_ref", userRef).
			Str("turf", *user.Mods[0].Turf).
			Msg("User already has a turf Region assigned")
		return
	}
	region := &HabitatObject{}
	err = c.bridge.MongoCollection.FindOne(
		c.bridge.mongoCtx,
		bson.M{
			"mods.0.type":    "Region",
			"mods.0.is_turf": true,
			"$or": bson.A{
				bson.M{"mods.0.resident": bson.M{"$exists": false}},
				bson.M{"mods.0.resident": ""},
			},
		}).
		Decode(region)
	if err != nil {
		return
	}
	// Targeted updates: only touch the two fields we're actually
	// changing. Whole-document writes would strip every Elko-side
	// field the Go struct doesn't model (restricted, lastConnectedDay,
	// etc.).
	if err = c.patchHabitatMod(region.Ref, bson.M{
		"mods.0.resident": user.Ref,
	}); err != nil {
		return
	}
	return c.patchHabitatMod(user.Ref, bson.M{
		"mods.0.turf": region.Ref,
	})
}

type hatcheryAppearance struct {
	headStyle         uint8
	hairPattern       uint8
	avatarOrientation uint8
	custom0           uint8
	custom1           uint8
}

func parseHatcheryAppearance(args []byte) (hatcheryAppearance, bool) {
	if len(args) < 5 {
		return hatcheryAppearance{}, false
	}
	return hatcheryAppearance{
		headStyle:         args[0],
		hairPattern:       args[1],
		avatarOrientation: args[2],
		custom0:           args[3],
		custom1:           args[4],
	}, true
}

func (c *ClientSession) createUserWithAppearance(fullName string, appearance *hatcheryAppearance) (err error) {
	var custom []int32
	var avatarOrientation uint8
	if appearance == nil {
		custom = []int32{
			int32(rand.Intn(15) + rand.Intn(15)*16),
			int32(rand.Intn(15) + rand.Intn(15)*16),
		}
		avatarOrientation = 0
	} else {
		custom = []int32{int32(appearance.custom0), int32(appearance.custom1)}
		avatarOrientation = appearance.avatarOrientation
	}
	user := &HabitatObject{
		Type: "user",
		Ref:  c.userRef,
		Name: fullName,
		Mods: []*HabitatMod{
			{
				Type:            StringP("Avatar"),
				FirstConnection: BoolP(true),
				// New users arrive corporeal. Ghost arrival was for landing
				// in crowded public regions (the 2017 fountain-era flow);
				// Immigration is effectively private, and first-timers were
				// bouncing without ever finding the deghost control.
				AmAGhost:        BoolP(false),
				X:               Uint8P(10),
				Y:               Uint8P(128 + uint8(rand.Intn(32))),
				BodyType:        StringP("male"),
				BankBalance:     Uint32P(50000),
				Custom:          Int32SP(custom),
				NittyBits:       Int32P(0),
				Orientation:     Uint8P(avatarOrientation),
			},
		},
	}
	c.log.Info().Interface("user", user).Bool("original_hatchery", appearance != nil).Msg("Creating new User")
	if err = c.upsertHabitatObj(user); err != nil {
		return
	}
	if appearance == nil {
		err = c.addDefaultHead(c.userRef, fullName)
	} else {
		err = c.addHead(c.userRef, fullName, appearance.headStyle, appearance.hairPattern)
	}
	if err != nil {
		return
	}
	if err = c.addPaperPrime(c.userRef, fullName); err != nil {
		return
	}
	if err = c.addDefaultTokens(c.userRef, fullName); err != nil {
		return
	}
	if err = c.ensureTurfAssigned(c.userRef); err != nil {
		return
	}
	user, err = c.findHabitatObj(c.userRef)
	if err != nil {
		return
	}
	c.user = user
	return
}

// validAvatarName gates minting a NEW user document from a client-supplied
// login name. The binary port receives arbitrary internet garbage (TLS
// handshakes, scanner probes): handleInitialClientMessage treats everything
// before the first ':' byte as the login name, so before this check every
// probe minted a user doc — and permanently leaked a turf, since
// ensureTurfAssigned runs on every creation. Printable ASCII only, starts
// alphanumeric, max 32 chars. Deliberately NOT applied to existing users:
// a doc already in mongo can always log back in, whatever its name.
var validAvatarName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._'-]{0,31}$`)

// errInvalidAvatarName marks an ensureUserCreated refusal under
// validAvatarName, so callers can tell "this name may never be born" apart
// from transient mongo errors. Every login path must END the session on it:
// in particular the JSON (web client) path must not relay the entercontext to
// Elko, because a name holding a non-BMP character (emoji: 4-byte UTF-8)
// kills Elko's UTF-8 decoder ("IOException: bad UTF-8 encoding"), and the
// resulting EOF looks like an Elko-side outage that the bridge then silently
// reconnects.
var errInvalidAvatarName = errors.New("invalid avatar name")

// invalidAvatarNameWhy is the refusal shown to a web client whose new
// avatar name was refused. Kept in sync with webclient/lib/avatar-name.mjs.
const invalidAvatarNameWhy = "Avatar names must start with a letter or digit and use only " +
	"the letters A-Z, digits 0-9, spaces, and . _ ' - (no emoji or accented letters)."

func (c *ClientSession) ensureUserCreated(fullName string) (err error) {
	c.userRef = fmt.Sprintf("user-%s", strings.Replace(
		strings.ToLower(fullName), " ", "_", -1))
	c.UserName = fullName
	c.log.Debug().Str("user_ref", c.userRef).Str("full_name", fullName).Msg("Resolved user ref")
	if c.firstConnection {
		var user *HabitatObject
		user, err = c.findHabitatObj(c.userRef)
		if err != nil {
			return
		}
		if user != nil {
			err = c.setFirstConnection()
			if err != nil {
				return
			}
			err = c.ensureTurfAssigned(c.userRef)
			if err != nil {
				return
			}
			user, err = c.findHabitatObj(c.userRef)
			if err != nil {
				return
			}
			c.user = user
			return
		}
		// No user doc: this login would mint a brand-new avatar, so the name
		// must look like one a person typed (see validAvatarName).
		if !validAvatarName.MatchString(fullName) {
			c.log.Warn().Str("full_name", fmt.Sprintf("%q", fullName)).Msg("Refusing to create user for invalid avatar name")
			return fmt.Errorf("%w %q", errInvalidAvatarName, fullName)
		}
		// A brand-new avatar is being born this session (whether via the
		// hatchery below or the immediate default create) — the presence alert gets the
		// birth-announcement variant.
		c.presenceNewUser = true
		// Hatchery is gated purely on CAPABILITY — no protocol test here. QLink/raw
		// binary C64 clients set hatcheryCapable at connect; the web client sets it
		// via hatchery:true on entercontext; bots never do, so they fall through to
		// the default avatar below.
		if c.bridge.OriginalHatchery && c.hatcheryCapable {
			c.hatcheryPending = true
			c.log.Info().Str("user_ref", c.userRef).Bool("json", c.jsonPassthrough).Msg("User has no avatar; starting original hatchery flow")
			return
		}
		err = c.createUserWithAppearance(fullName, nil)
	}
	return
}

func (c *ClientSession) nextClientMsg() ([]byte, error) {
	for {
		nextByte, err := c.clientReader.ReadByte()
		if err != nil {
			return []byte{}, err
		}
		if nextByte == QLINK_FRAME_START {
			break
		} else {
			c.log.Debug().Hex("byte", []byte{nextByte}).Msg("Received unframed byte")
		}
	}
	msgLength, err := c.clientReader.ReadByte()
	if err != nil {
		return []byte{}, err
	}
	msgBytes := make([]byte, int(msgLength))
	_, err = io.ReadFull(c.clientReader, msgBytes)
	if err != nil {
		return []byte{}, err
	}
	nextByte, err := c.clientReader.ReadByte()
	if err != nil {
		return msgBytes, err
	}
	if nextByte != QLINK_FRAME_END {
		c.log.Debug().Hex("byte", []byte{nextByte}).Msg("Did not receive frame end byte")
	}
	msg := DescapeQLinkMsg(msgBytes)
	if log.Trace().Enabled() {
		log.Trace().Msgf("RECV: %s -> %d", c.clientConn.RemoteAddr().String(), msg)
	}
	return msg, nil
}

func (c *ClientSession) connectToElko() error {
	c.log.Debug().Str("elko_host", c.bridge.elkoHost).Msg("Connecting to Elko")
	conn, err := net.Dial("tcp", c.bridge.elkoHost)
	if err != nil {
		return err
	}
	c.closeMutex.Lock()
	c.elkoConn = conn
	if c.doneClosed || c.elkoForcedExit {
		// The session ended while we were dialing. Close() may already have
		// looked at the old elkoConn, so drop the new one here and start no
		// goroutines. Not an error: the initial-connect callers treat an
		// error as "Elko unreachable" and exit the whole bridge.
		c.closeMutex.Unlock()
		_ = conn.Close()
		return nil
	}
	c.elkoConnCtx, c.elkoConnCancel = context.WithCancel(context.Background())
	// Adds for both elkoReader and elkoWriter must happen on the launching
	// goroutine, before they're started, to satisfy sync.WaitGroup's contract.
	// Doing them under closeMutex also orders them before Close()'s Wait.
	c.wg.Add(2)
	c.elkoWg.Add(2)
	c.closeMutex.Unlock()
	// Per-call ready channels instead of a shared WaitGroup — reconnect
	// cycles would otherwise have Add and a previous Wait race without
	// explicit happens-before (race detector flags this; in pathological
	// scheduling it can deadlock the WaitGroup mid-reuse).
	readerReady := make(chan struct{}, 1)
	writerReady := make(chan struct{}, 1)
	go c.elkoReader(readerReady)
	go c.elkoWriter(writerReady)
	<-readerReady
	<-writerReady
	return nil
}

func (c *ClientSession) reconnectToElko(immediate bool, context string) {
	c.log.Debug().Msg("Reconnecting to Elko")
	_ = c.elkoConn.Close()
	select {
	case c.elkoDone <- struct{}{}:
	default:
	}
	c.elkoWg.Wait()
	err := c.connectToElko()
	if err != nil {
		// Elko reachability is a hard invariant — see Bridge.Run.
		c.log.Fatal().Err(err).Str("elko_host", c.bridge.elkoHost).Msg("Could not reconnect to Elko")
	}
	if immediate {
		c.enterContext(context)
	}
}

// recoverElkoConnection is the silent-reconnect path invoked from
// elkoReader / elkoWriter when the bridge-side TCP to habiproxy
// drops mid-session. The typical trigger isn't a real outage — it's
// habiproxy's disconnectProxy() firing after elko closed its
// server-side TCP at the end of a normal changeContext, which races
// the bridge's followup entercontext.
//
// Recovery is bounded: dial habiproxy a few times with backoff, and
// if every attempt fails (real container outage, network blip
// extending past ~30s) fall back to tearing down the bot session via
// Close() — that preserves the issue #505 idle-bot-during-restart
// recovery behavior by surfacing the disconnect to HabiBot's
// reconnect loop. On success the bridge re-enters the most recent
// context so the in-flight region transit completes.
//
// Only one recovery runs at a time, so we never end up with two live
// writer goroutines pulling from one elkoSendChan. What happens to a
// request that arrives while one is running depends on connGen, the
// connection that failed:
//
//   - An older connection: ignored. elkoReader and elkoWriter often both
//     report the same drop, and one recovery covers both.
//   - The current connection, i.e. the one this recovery just opened:
//     remembered in elkoRecoveryPending, and the running recovery does
//     another pass. Dropping this request used to strand the session: while
//     the Elko container restarts, Docker's proxy accepts our connection and
//     closes it at once, so the new elkoReader reported the drop before the
//     recovery that started it had returned.
//
// The extra passes use no timers. They are bounded by counting: after
// maxUnprovenElkoReconnects passes in a row without the avatar arriving in a
// region, the session is closed so the client reconnects from scratch.
func (c *ClientSession) recoverElkoConnection(connGen uint64) {
	c.closeMutex.Lock()
	if c.doneClosed || c.elkoForcedExit || connGen != c.elkoConnGen {
		c.closeMutex.Unlock()
		return
	}
	if c.elkoRecovering {
		c.elkoRecoveryPending = true
		c.closeMutex.Unlock()
		return
	}
	c.elkoRecovering = true
	c.elkoConnGen++ // later reports about the failed connection are stale
	c.closeMutex.Unlock()

	for {
		usable := c.recoverElkoPass()

		// Check for a pending request and clear elkoRecovering in ONE critical
		// section. A drop reported before it is seen here; a drop reported
		// after it starts its own recovery. Neither can be lost.
		c.closeMutex.Lock()
		again := usable && c.elkoRecoveryPending && !c.doneClosed && !c.elkoForcedExit
		c.elkoRecoveryPending = false
		if !again {
			c.elkoRecovering = false
			c.closeMutex.Unlock()
			return
		}
		c.elkoConnGen++
		c.closeMutex.Unlock()
	}
}

// recoverElkoPass replaces the Elko connection once and re-enters the region.
// It returns false if the session is closing and recovery must stop. Only
// recoverElkoConnection may call it.
func (c *ClientSession) recoverElkoPass() bool {
	// Tear down the current reader/writer goroutines cleanly. Tell the
	// writer to stop, close the conn so any blocked read returns, and wait
	// for both to exit.
	_, _, connCancel := c.elkoConnState()
	connCancel()
	_ = c.elkoConn.Close()
	c.elkoWg.Wait()

	// Decide which region to re-enter. Priority:
	//   1. bridgeAutoEnteredContext — set in handleElkoMessageJson's
	//      changeContext branch BEFORE enterContext wipes nextRegion,
	//      so this is the only field that still names the in-flight
	//      transit target after the elko-side disconnect that happens
	//      right after a JSON-passthrough region change. Without this
	//      branch the recovery falls back to c.regionRef (the OLD
	//      region) and re-enters there — visible to the bot as "I
	//      asked to walk south but ended up back where I started",
	//      which then loops every wanderTick.
	//   2. nextRegion — for the binary path where enterContext hasn't
	//      run yet (it's gated on the client's MESSAGE_DESCRIBE).
	//   3. elkoRecoverRegion — an earlier pass tried to enter this region
	//      but the avatar has not arrived yet.
	//   4. regionRef — steady-state recovery (no in-flight transit).
	//
	// All of these fields are written under c.stateMu (in
	// handleElkoMessage / handleElkoMessageJson); read them under the
	// same lock to keep the race detector happy and our view consistent.
	c.stateMu.Lock()
	region := c.bridgeAutoEnteredContext
	if region == "" {
		region = c.nextRegion
	}
	if region == "" {
		region = c.elkoRecoverRegion
	}
	if region == "" {
		region = c.regionRef
	}
	c.elkoRecoverRegion = region
	// A JSON client that has asked to enter (userRef is set) but has not
	// arrived anywhere leaves us nothing to re-enter, and it will not ask
	// again on this connection. A hatchery user is still customizing and will
	// send its entry later.
	entryLost := region == "" && c.jsonPassthrough && c.userRef != "" && !c.hatcheryPending
	unproven := c.elkoUnprovenReconnects
	c.elkoUnprovenReconnects++
	c.stateMu.Unlock()

	if entryLost {
		c.log.Error().
			Msg("Elko dropped before the first region entry completed; tearing down session for client to retry")
		go c.Close()
		return false
	}
	if unproven >= maxUnprovenElkoReconnects {
		c.log.Error().Int("reconnects", unproven).Str("region", region).
			Msg("Elko keeps dropping new connections before region entry; tearing down session for client to retry")
		go c.Close()
		return false
	}

	var dialErr error
	backoff := 250 * time.Millisecond
	for attempt := 1; attempt <= 5; attempt++ {
		c.closeMutex.Lock()
		bailingOut := c.doneClosed || c.elkoForcedExit
		c.closeMutex.Unlock()
		if bailingOut {
			return false
		}
		if dialErr = c.connectToElko(); dialErr == nil {
			c.log.Info().Int("attempt", attempt).Str("region", region).
				Msg("Silent reconnect to Elko succeeded")
			break
		}
		c.log.Warn().Err(dialErr).Int("attempt", attempt).Dur("backoff", backoff).
			Msg("Silent reconnect to Elko failed; will retry")
		time.Sleep(backoff)
		if backoff < 4*time.Second {
			backoff *= 2
		}
	}
	if dialErr != nil {
		c.log.Error().Err(dialErr).
			Msg("Silent reconnect cycle exhausted; tearing down session for HabiBot to retry")
		go c.Close()
		return false
	}

	// Re-enter the region the bot/client was in (or moving to). For
	// JSON-passthrough this drives the bot back into the world
	// immediately. For binary clients this preempts the client's
	// MESSAGE_DESCRIBE so the new region's make storm starts flowing
	// without waiting on the C64 to notice the timeout — which it
	// often doesn't, hence the historical "infinite region transfer"
	// symptom.
	if region != "" {
		connGen, _, _ := c.elkoConnState()
		// stateMu: the new elkoReader may already be handling Elko's answer
		// while enterContext resets the session state.
		c.stateMu.Lock()
		c.enterContextOnConn(region, connGen)
		c.stateMu.Unlock()
	}
	return true
}

// proxyV1Sig is the fixed prefix of a PROXY protocol v1 header line.
const proxyV1Sig = "PROXY "

// parseProxyV1Line extracts the source address from a PROXY protocol v1
// header line ("PROXY TCP4 <src> <dst> <srcport> <dstport>\r\n").
// Returns ok=false for UNKNOWN or malformed lines.
func parseProxyV1Line(line []byte) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(string(line)))
	if len(fields) < 6 || fields[0] != "PROXY" {
		return "", false
	}
	if fields[1] != "TCP4" && fields[1] != "TCP6" {
		return "", false
	}
	if net.ParseIP(fields[2]) == nil {
		return "", false
	}
	if _, err := strconv.Atoi(fields[4]); err != nil {
		return "", false
	}
	return net.JoinHostPort(fields[2], fields[4]), true
}

// trustedProxyNets are extra peers allowed to assert a PROXY-header origin,
// from BRIDGE_TRUSTED_PROXIES (comma-separated IPs or CIDRs). Escape hatch
// for topologies where the on-box proxy's connections don't arrive from a
// loopback/private/self address (e.g. a NAT hairpin); unset means no extras.
var trustedProxyNets = parseTrustedProxies(os.Getenv("BRIDGE_TRUSTED_PROXIES"))

func parseTrustedProxies(spec string) []*net.IPNet {
	var nets []*net.IPNet
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(part); err == nil {
			nets = append(nets, n)
			continue
		}
		if ip := net.ParseIP(part); ip != nil {
			bits := len(ip) * 8
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		log.Warn().Str("entry", part).Msg("BRIDGE_TRUSTED_PROXIES: ignoring unparseable entry")
	}
	return nets
}

// trustedProxyPeer reports whether this connection's peer may assert a
// PROXY-header origin: loopback, RFC1918 (docker networks), the bridge's
// own local address (a self-connection), or a BRIDGE_TRUSTED_PROXIES entry.
func (c *ClientSession) trustedProxyPeer() bool {
	host, _, err := net.SplitHostPort(c.clientConn.RemoteAddr().String())
	if err != nil {
		return false
	}
	peer := net.ParseIP(host)
	if peer == nil {
		return false
	}
	if peer.IsLoopback() || peer.IsPrivate() {
		return true
	}
	if c.clientConn.LocalAddr() != nil {
		if localHost, _, lerr := net.SplitHostPort(c.clientConn.LocalAddr().String()); lerr == nil && localHost == host {
			return true
		}
	}
	for _, n := range trustedProxyNets {
		if n.Contains(peer) {
			return true
		}
	}
	return false
}

// maybeConsumeProxyHeader consumes an optional PROXY protocol v1 header at
// the head of the client stream. Web clients reach the bridge through
// Caddy -> pushserver, so their TCP peer is always an on-box proxy address
// and every web session used to log the same useless IP; pushserver
// prepends a PROXY line carrying the browser's real address (taken from
// Caddy's X-Forwarded-For).
//
// The header is CONSUMED from any peer but HONORED only from trusted ones
// (trustedProxyPeer). Consume-unconditionally is a hard-won invariant: no
// client protocol starts with these six bytes (QLink frames start 0x5A,
// JSON clients '{'), and leaving an unconsumed "PROXY ..." line on the
// stream poisons the first-byte protocol sniff in Run() — on 2026-07-19
// that diverted every prod web login into the QLink branch and broke
// them all. Worst case now is discarding one garbage line from a scanner.
// Spoofing stays impossible: an untrusted peer's claimed address is
// logged and ignored, never used.
func (c *ClientSession) maybeConsumeProxyHeader() {
	// Peek(1) before Peek(len): Peek(n) blocks until n bytes arrive, and
	// only the proxy path ever starts with 'P' (QLink starts 0x5A, JSON
	// clients '{'), so this can't stall a real client that sends one byte
	// and waits. The proxy writes the whole header in a single segment.
	peek, err := c.clientReader.Peek(1)
	if err != nil || peek[0] != proxyV1Sig[0] {
		return
	}
	sig, err := c.clientReader.Peek(len(proxyV1Sig))
	if err != nil || string(sig) != proxyV1Sig {
		return
	}
	// 107 bytes is the v1 spec's maximum header length.
	line, err := readFirstLineEitherTerminator(c.clientReader, 107)
	if err != nil {
		return
	}
	// The line reader stops at the '\r' of the "\r\n" terminator; consume
	// the '\n' too so protocol sniffing sees the client's first real byte.
	if len(line) > 0 && line[len(line)-1] == '\r' {
		if next, perr := c.clientReader.Peek(1); perr == nil && next[0] == '\n' {
			c.clientReader.ReadByte()
		}
	}
	addr, ok := parseProxyV1Line(line)
	if !ok {
		c.log.Warn().Str("line", fmt.Sprintf("%q", line)).Msg("Consumed malformed PROXY header (ignored)")
		return
	}
	if !c.trustedProxyPeer() {
		c.log.Warn().
			Str("claimed_ip", addr).
			Str("peer", c.clientConn.RemoteAddr().String()).
			Msg("PROXY header from untrusted peer — consumed but ignored (BRIDGE_TRUSTED_PROXIES extends trust)")
		return
	}
	c.realClientAddr = addr
	c.log = log.With().
		Str("ip", addr).
		Str("proxy_peer", c.clientConn.RemoteAddr().String()).
		Str("session_id", c.sessionID).
		Logger()
	if c.span != nil {
		c.span.SetAttributes(observability.IPAttr(addr))
	}
}

// RealClientAddr is the best-known origin for this session: the
// PROXY-protocol-reported browser address when the connection came through
// the on-box websocket proxy, else the socket peer.
func (c *ClientSession) RealClientAddr() string {
	if c.realClientAddr != "" {
		return c.realClientAddr
	}
	return c.clientConn.RemoteAddr().String()
}

func (c *ClientSession) Run() {
	c.maybeConsumeProxyHeader()
	// Peek ONE byte to decide broad protocol class. Any client sends
	// at least one byte promptly after the TCP handshake (QLink Reset
	// frame starts with 0x5A, JSON clients with '{', legacy
	// colon-prefix with an ASCII user-name letter). We intentionally
	// avoid peeking further because bufio.Reader.Peek(N) blocks until
	// N bytes are in the buffer OR the stream closes — a QLink C64
	// client sends ~11 bytes of Reset frame and then waits for a
	// reply, so Peek(256) would hang forever on that setup.
	peek, err := c.clientReader.Peek(1)
	if err != nil || len(peek) == 0 {
		c.log.Error().Err(err).Msg("client closed before sending any data")
		go c.Close()
		return
	}
	if peek[0] == '{' {
		// JSON-based client (Habilink preamble or pure passthrough).
		// Consume the first line to distinguish, then restore it onto
		// the reader so the downstream handler can re-process it
		// naturally.
		//
		// Accept either '\n' (modern clients, KERNAL RS-232 on PC) or
		// '\r' (C64 launcher convention — see Launcher/launcher.c's
		// login_json which terminates JSON with 0x0D 0x0D). ReadBytes
		// on a single delimiter would hang forever for C64 clients.
		firstLine, lerr := readFirstLineEitherTerminator(c.clientReader, 512)
		if lerr != nil && lerr != io.EOF {
			c.log.Error().Err(lerr).Msg("failed reading first JSON line")
			go c.Close()
			return
		}
		// Prepend the consumed line back onto the reader. Anything
		// buffered after it in the original reader is preserved via
		// MultiReader.
		c.clientReader = bufio.NewReader(io.MultiReader(
			bytes.NewReader(firstLine), c.clientReader))
		if isHabilinkLoginPreamble(firstLine) {
			c.runHabilink()
			return
		}
		defer c.wg.Done()
		c.jsonPassthrough = true
		// Bots/JSON clients don't simulate a 1200 baud modem; throttling
		// them at 120 bytes/sec causes region transitions to silently
		// drop the changeContext (the make storm queues behind it and
		// the bot starves). Disable the rate limit for this connection.
		c.clientConn.SetUnlimited()
		c.log.Info().Msg("JSON passthrough session connected.")
		c.runJsonPassthrough()
		return
	}
	if c.qlinkMode {
		// First byte isn't '{' — must be a raw QLink frame
		// (0x5A CMD_START). Hand off to the Habilink handler which
		// now skips its JSON preamble reader and goes straight to
		// the QLink frame loop.
		c.runHabilink()
		return
	}
	defer c.wg.Done()

	c.log.Info().Msg("ClientSession connected.")

	// Raw binary (C64) clients run the native hatchery handshake → always capable.
	c.hatcheryCapable = true

	if err := c.connectToElko(); err != nil {
		// Elko reachability is a hard invariant — see Bridge.Run.
		c.log.Fatal().Err(err).Str("elko_host", c.bridge.elkoHost).Msg("Unable to connect to Elko")
	}

	for {
		data, err := c.nextClientMsg()
		if err != nil {
			c.log.Error().Err(err).Msg("Error reading from Habitat client")
			go c.Close()
			return
		}
		if !c.connected {
			c.handleInitialClientMessage(data)
		} else {
			c.handleClientMessage(data)
		}
	}
}

// readFirstLineEitherTerminator reads bytes from r up to and including
// the first '\n' or '\r', whichever comes first, capped at max bytes.
// Unlike bufio.Reader.ReadBytes which takes a single delimiter, this
// handles both conventions:
//
//   - Modern clients (the legacy JS bridge's thin clients, pure Elko
//     JSON consumers) terminate with '\n'.
//   - The C64 launcher (Launcher/launcher.c's login_json) terminates
//     with 0x0D (CR) because KERNAL RS-232 uses Commodore line
//     convention. ReadBytes('\n') would block forever waiting for a
//     byte the C64 never transmits.
//
// Returns the line INCLUDING the terminator byte so the caller can
// re-inject it verbatim into a MultiReader for downstream handlers.
func readFirstLineEitherTerminator(r *bufio.Reader, max int) ([]byte, error) {
	buf := make([]byte, 0, 128)
	for i := 0; i < max; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return buf, err
		}
		buf = append(buf, b)
		if b == '\n' || b == '\r' {
			return buf, nil
		}
	}
	return buf, fmt.Errorf("first line exceeded %d bytes without terminator", max)
}

// isHabilinkLoginPreamble distinguishes Habilink's JSON login line
// (`{"to":"bridge","op":"LOGIN","name":"..."}` followed by QLink wire
// frames) from a pure JSON-passthrough client (which speaks Elko JSON
// continuously). Both start with '{'. We look at a peek window of the
// first packet for the `"LOGIN"` op marker; Habilink's preamble always
// contains it and no Elko op does.
func isHabilinkLoginPreamble(peek []byte) bool {
	nl := len(peek)
	if idx := indexByte(peek, '\n'); idx >= 0 {
		nl = idx
	}
	firstLine := peek[:nl]
	return containsSubslice(firstLine, []byte(`"LOGIN"`)) ||
		containsSubslice(firstLine, []byte(`"op":"LOGIN"`))
}

func indexByte(b []byte, c byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func containsSubslice(hay, needle []byte) bool {
	if len(needle) == 0 || len(hay) < len(needle) {
		return len(needle) == 0
	}
	for i := 0; i <= len(hay)-len(needle); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// runJsonPassthrough is the entry point for JSON-mode clients (thin/web
// clients that speak Elko JSON directly rather than the binary Habitat
// protocol). The bridge mostly relays bytes, but must still:
//
//   - Ensure the Elko user object exists in mongo on "entercontext"
//     (the binary path does this via the <name>: prefix; JSON clients
//     never send that, so we extract from the "user" field).
//   - Reconnect to Elko on "changeContext" messages from the server
//     (handled in elkoReader's handleElkoMessageJson path).
//   - Synthesize FINGER_IN_QUE + I_AM_HERE when Elko sends "ready"
//     after the user's avatar arrives — the C64 client would emit
//     these naturally on region unpack completion, and Elko waits
//     for them before activating the avatar.
func (c *ClientSession) runJsonPassthrough() {
	if err := c.connectToElko(); err != nil {
		c.log.Fatal().Err(err).Str("elko_host", c.bridge.elkoHost).Msg("Unable to connect to Elko")
	}
	tp := textproto.NewReader(c.clientReader)
	for {
		line, err := tp.ReadLineBytes()
		if err != nil {
			c.log.Error().Err(err).Msg("Error reading from JSON client")
			// The web client (window) went away. Flip the teardown flag BEFORE closing
			// elkoConn: closing the elko socket unblocks elkoReader with a "use of closed
			// network connection" error, and if doneClosed isn't set yet it misreads that as
			// an ELKO-side outage and fires recoverElkoConnection() — which re-dials elko and
			// re-enters the avatar's context, resurrecting a clientless avatar in the region.
			// closeChannels() sets doneClosed so elkoReader classifies its unblock as teardown
			// and the avatar logs out cleanly. (Idempotent; Close() calls it again.)
			c.closeChannels()
			// Close elkoConn synchronously so elkoReader unblocks from its
			// ReadLineBytes immediately rather than continuing to drain
			// late server-side broadcasts onto the now-dead client socket.
			_ = c.elkoConn.Close()
			go c.Close()
			return
		}
		if len(line) == 0 {
			continue
		}
		observability.IncMessagesIn(c.ctx, observability.PeerAttr("client"))
		if c.log.Trace().Enabled() {
			c.log.Trace().Bytes("msg", line).Msg("<-CLIENT JSON")
		}
		// Peek at the op/user fields to intercept entercontext — need
		// to ensure the user exists in mongo before Elko processes the
		// request. Unmarshal errors are non-fatal; the Elko side will
		// reject malformed messages.
		var msg ElkoMessage
		if jerr := json.Unmarshal(line, &msg); jerr == nil {
			// A hatchery-capable web client (see entercontext below) sends
			// op "CUSTOMIZE" with the five appearance bytes once the user has
			// finished the customizer. Intercept it: build the real avatar and
			// then enter the deferred context. Never relayed to Elko.
			if msg.Op != nil && *msg.Op == "CUSTOMIZE" {
				c.handleJsonHatcheryCustomize(&msg)
				continue
			}
			// Speech to an oracular object (ASK a fountain/crystal ball, WISH on a genie)
			// → the Discord oracle-requests relay. Observation only; the line is still
			// relayed to elko verbatim below.
			if msg.Op != nil && (*msg.Op == "ASK" || *msg.Op == "WISH") &&
				msg.To != nil && msg.Text != nil {
				c.stateMu.Lock()
				c.noteOracleAskLocked(*msg.Op, *msg.To, *msg.Text)
				c.stateMu.Unlock()
			}
			if msg.Op != nil && *msg.Op == "entercontext" && msg.User != nil {
				userName := strings.TrimPrefix(*msg.User, "user-")
				c.stateMu.Lock()
				// The web client advertises it can run the customizer via
				// hatchery:true; bots never do, so they keep the default avatar.
				if msg.Hatchery != nil && *msg.Hatchery {
					c.hatcheryCapable = true
				}
				// Suppression: if the bridge already entered this
				// exact context on the client's behalf (after a
				// server-initiated changeContext), skip forwarding
				// the client's redundant entercontext. Forwarding it
				// would create a SECOND user-session in elko (new
				// user-X-NNNN ref) racing the one the bridge already
				// established, doubling the noid table footprint per
				// region transit and causing the static region items
				// (Ground, Sky, Flag, ...) to leak / end up at
				// noid=256 for whoever logs in next. habibot.js's
				// walkToExit historically did this dance because the
				// old JS bridge required it; bridge_v2 doesn't.
				if msg.Context != nil && c.bridgeAutoEnteredContext != "" && *msg.Context == c.bridgeAutoEnteredContext {
					c.log.Debug().Str("ctx", *msg.Context).
						Msg("Suppressing redundant entercontext (bridge already auto-entered after changeContext)")
					c.bridgeAutoEnteredContext = ""
					c.stateMu.Unlock()
					continue
				}
				if uerr := c.ensureUserCreated(userName); uerr != nil {
					// A refused new-avatar name ends the session HERE: never relay it to
					// Elko (see errInvalidAvatarName — emoji kill Elko's decoder).
					if errors.Is(uerr, errInvalidAvatarName) {
						c.refuseInvalidAvatarNameLocked()
						c.stateMu.Unlock()
						return
					}
					c.log.Error().Err(uerr).Str("user", userName).
						Msg("Could not ensure User created, relaying entercontext anyway")
				}
				// One live session per user (web-client path). ensureUserCreated has resolved
				// c.userRef, and this is NOT a suppressed redundant entercontext, so we're a real
				// new login: force-close any prior session for this same userRef now, before we
				// relay to elko. Otherwise the old connection lingers (a refresh's stale WS), elko
				// kicks it for the duplicate, its silent-reconnect resurrects it, and the user ends
				// up doubly present — word balloons render twice. Runs on a goroutine (takes other
				// sessions' locks); userRef passed by value, read here under the stateMu we hold.
				go c.bridge.closeOtherSessionsForUser(c, c.userRef)
				// Brand-new hatchery-capable user: hold this entry, stream the
				// synthetic customizer make-storm, and wait for CUSTOMIZE — do NOT
				// relay the entercontext to Elko (the avatar doesn't exist yet).
				if c.hatcheryPending {
					if msg.Context != nil {
						c.pendingHatcheryEnter = *msg.Context
					}
					c.beginJsonHatchery()
					c.stateMu.Unlock()
					continue
				}
				c.bindAvatar(userName)
				c.UserName = userName
				// ensureUserCreated normalizes the user ref (lowercase,
				// underscores for spaces). The bot may have sent a
				// mixed-case ref (e.g. "user-SageBot"); the mongo doc
				// got created as "user-sagebot". If we forward the
				// original line verbatim, Elko looks up the wrong-cased
				// ref, doesn't find the user, and EOFs the connection.
				// Symptom: the bot is stuck firstConnection=true /
				// amAGhost=true forever. Rewrite the user field to the
				// canonical ref before forwarding.
				if c.userRef != "" && *msg.User != c.userRef {
					if rewritten, rerr := rewriteJsonField(line, "user", c.userRef); rerr == nil {
						line = rewritten
					} else {
						c.log.Warn().Err(rerr).Str("orig", *msg.User).Str("canonical", c.userRef).
							Msg("Could not canonicalize entercontext.user; forwarding as-is")
					}
				}
				// A non-suppressed entercontext means the client
				// genuinely wants to enter a context — clear any
				// stale auto-enter tracking from a prior transit.
				c.bridgeAutoEnteredContext = ""
				// The C64 never sends a context: the pre-loader identifies the user, then
				// IM_ALIVE→DESCRIBE lets the bridge pick the entry region (lastArrivedIn, else
				// default — see the binary DESCRIBE handler ~line 2001). The JSON web client does
				// the same: it omits `context`, so resolve it here the same way. ensureUserCreated
				// above already cached c.user; load it if a returning (non-first) connection
				// skipped that. Elko requires a context, so inject the resolved one before relaying.
				if msg.Context == nil || *msg.Context == "" {
					if c.user == nil && c.userRef != "" {
						if u, uerr := c.findHabitatObj(c.userRef); uerr == nil && u != nil {
							c.user = u
						}
					}
					context := c.bridge.Context
					if c.user != nil && len(c.user.Mods) > 0 &&
						c.user.Mods[0].LastArrivedIn != nil && *c.user.Mods[0].LastArrivedIn != "" {
						context = *c.user.Mods[0].LastArrivedIn
					}
					if context != "" {
						if rewritten, rerr := rewriteJsonField(line, "context", context); rerr == nil {
							line = rewritten
							c.log.Debug().Str("context", context).
								Msg("Resolved entry context for context-less entercontext (web client)")
						} else {
							c.log.Warn().Err(rerr).Str("context", context).
								Msg("Could not inject entry context; forwarding without")
						}
					}
				}
				c.stateMu.Unlock()
			}
		}
		// Relay the raw JSON to Elko verbatim so we don't lose any
		// fields that our Go structs don't model.
		if err := c.sendRawToElko(line); err != nil {
			c.log.Error().Err(err).Msg("Could not forward JSON to Elko")
			// Flip teardown BEFORE closing elkoConn so elkoReader classifies its unblock as
			// teardown, not an elko-side outage (which would trigger recoverElkoConnection and
			// resurrect the avatar). See the client-read error path above.
			c.closeChannels()
			_ = c.elkoConn.Close()
			go c.Close()
			return
		}
		// `disconnect` is the client telling us "I'm done." Elko closes
		// its session immediately and will RST any further client traffic
		// — so stop reading. We let elkoReader finish draining whatever
		// Elko sends in the disconnect window (leave events, late
		// broadcasts) before Close() tears the rest down. Quietly
		// schedule the close; some clients (e.g. telko's quit.elko run
		// twice via -f and -e) follow disconnect with extra messages,
		// and we'd rather drop those silently than RST and log errors.
		if msg.Op != nil && *msg.Op == "disconnect" {
			c.log.Debug().Msg("Client requested disconnect")
			go c.Close()
			return
		}
	}
}

// sendRawToElko queues a raw JSON line for elkoWriter to frame and write.
// This preserves JSON-passthrough fields that ElkoMessage does not model
// while keeping elkoWriter as the only goroutine that writes to elkoConn.
//
// If Elko drops first, the line stays queued for the connection that recovery
// opens. A caller that holds stateMu must use sendRawToElkoLocked instead.
func (c *ClientSession) sendRawToElko(line []byte) error {
	return c.sendRawToElkoUntil(line, nil)
}

// sendRawToElkoLocked is sendRawToElko for callers holding stateMu, including
// elkoReader's message handlers. It gives up when the current connection's
// writer stops: recovery needs stateMu and waits for elkoReader to exit, so
// waiting here for the next connection would deadlock.
func (c *ClientSession) sendRawToElkoLocked(line []byte) error {
	_, connCtx, _ := c.elkoConnState()
	return c.sendRawToElkoUntil(line, connCtx.Done())
}

// sendRawToElkoUntil queues line and waits for it to be written, giving up if
// connDone closes. A nil connDone never does.
func (c *ClientSession) sendRawToElkoUntil(line []byte, connDone <-chan struct{}) error {
	raw := append([]byte(nil), line...)
	writeDone := make(chan error, 1)
	msg := &outboundElkoMessage{
		rawJSON:   raw,
		writeDone: writeDone,
	}
	select {
	case c.elkoSendChan <- msg:
	case <-connDone:
		return fmt.Errorf("elko connection dropped")
	case <-c.elkoDone:
		return fmt.Errorf("elko writer closed")
	case <-c.done:
		return fmt.Errorf("client session closed")
	}
	select {
	case err := <-writeDone:
		return err
	case <-connDone:
		return fmt.Errorf("elko connection dropped before raw message was written")
	case <-c.elkoDone:
		return fmt.Errorf("elko writer closed before raw message was written")
	case <-c.done:
		return fmt.Errorf("client session closed before raw message was written")
	}
}

func (c *ClientSession) sendHatcheryStateToHabiproxy(state string) error {
	msg := habiproxyHatcheryStateMessage{
		To:      "habiproxy",
		Op:      "HATCHERY_STATE",
		State:   state,
		Avatar:  c.UserName,
		User:    c.userRef,
		Session: c.sessionID,
	}
	bytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.sendRawToElkoLocked(bytes)
}

// sendOpToElko marshals a minimal ElkoMessage (to/op) to JSON and forwards
// it to Elko with the framing terminator. Used for the synthesized
// FINGER_IN_QUE / I_AM_HERE handshake messages in JSON passthrough mode.
func (c *ClientSession) sendOpToElko(to, op string) error {
	msg := &ElkoMessage{To: &to, Op: &op}
	bytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.sendRawToElkoLocked(bytes)
}

// handleElkoMessageJson relays an Elko message to a JSON-passthrough
// client with the minimum set of state transitions required to keep
// Elko's session machinery happy:
//
//   - On `make` with `you:true`, mark the session as waiting for avatar
//     contents so the next `ready` triggers the handshake.
//   - On `changeContext`, remember the target region and reconnect the
//     Elko TCP socket (mirrors binary-mode behavior).
//   - On `ready` while waiting, synthesize FINGER_IN_QUE + I_AM_HERE
//     toward Elko and swallow the `ready` (the client didn't need it).
//   - Everything else: relay the raw bytes to the client verbatim.
func (c *ClientSession) handleElkoMessageJson(raw []byte, msg *ElkoMessage) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	// "you:true" on an avatar make → track so we can synthesize the
	// arrival handshake on the next "ready".
	// Server-forced session exit (kicked, full, or — the common case
	// for wandering bots — whycode:"badcontext" when the target region
	// isn't in the object DB). The binary path Close()s on this (see
	// handleElkoMessage); the JSON path must too, otherwise the EOF that
	// Elko sends right after the exit trips recoverElkoConnection, which
	// re-enters the same dead context and hot-loops. Set elkoForcedExit
	// synchronously (this runs in the elkoReader goroutine, before that
	// same goroutine reads the following EOF) so the reconnect path is
	// suppressed deterministically, relay the exit so the bot learns why,
	// then tear the session down for HabiBot's reconnect loop.
	if msg.Op != nil && *msg.Op == "exit" && msg.To != nil && *msg.To == "session" {
		whyCode, why := "", ""
		if msg.WhyCode != nil {
			whyCode = *msg.WhyCode
		}
		if msg.Why != nil {
			why = *msg.Why
		}
		c.log.Warn().Str("whycode", whyCode).Str("why", why).
			Msg("Elko forced session exit; tearing down (no silent reconnect)")
		c.writeJsonToClient(raw)
		c.closeMutex.Lock()
		c.elkoForcedExit = true
		c.closeMutex.Unlock()
		go c.Close()
		return
	}

	if msg.Op != nil && *msg.Op == "make" && msg.You != nil && *msg.You {
		c.noteElkoRegionEntered()
		c.waitingForAvatarContents = true
		c.regionRef = ""
		if msg.To != nil {
			c.regionRef = *msg.To
		}
		// Remember our own noid in this region so we can recognize our own APPEARING_$ below.
		if msg.Obj != nil && len(msg.Obj.Mods) > 0 {
			mod := msg.Obj.Mods[0]
			if mod.Noid != nil {
				n := uint8(*mod.Noid)
				c.avatarNoid = &n
			}
			// Arriving AS a ghost (incl. auto-ghost into a full region): ghosts skip the
			// I_AM_HERE→APPEARING_$ handshake, so clear the transit latch now rather than waiting
			// for an APPEARING_$ that never comes; otherwise a later in-region deghost is held.
			if modIsGhost(mod) {
				c.bridge.transit.clear(c.userRef)
			}
			c.presenceHidden = modIsHiddenAvatar(mod)
		}
		c.notePresenceArrivalLocked()
	}

	// Transit complete for our own avatar: clear our global transit latch on our own APPEARING_$
	// (not on `ready`, which fires too early for other sessions to see the latch while they
	// forward our arrival make to them).
	if msg.Op != nil && *msg.Op == "APPEARING_$" && msg.Appearing != nil &&
		c.avatarNoid != nil && uint16(*c.avatarNoid) == *msg.Appearing {
		c.bridge.transit.clear(c.userRef)
	}

	if msg.Type == "changeContext" {
		if msg.Context != nil {
			c.nextRegion = *msg.Context
		}
		// In JSON-passthrough mode, the bridge owns the region transit.
		// Previously this called reconnectToElko, which closed the
		// bridge↔habiproxy TCP and reopened it just to send entercontext
		// for the new region — visible to operators as a per-transition
		// "Disconnecting Habiproxy connection... Habiproxy client
		// connected" pair on every walkToExit.
		//
		// Habiproxy now cycles only its own server-side connection on
		// changeContext (see pushserver/habiproxy/session.js
		// cycleServerSide), so the bridge's socket can stay alive
		// across region transitions. We just enter the new context on
		// the existing socket — habiproxy will lazily open a fresh
		// elko TCP and forward the entercontext, and the elko-side
		// fresh UserActor accepts it the same way it would after a
		// full reconnect.
		//
		// bridgeAutoEnteredContext suppresses any redundant entercontext
		// the bot fires (e.g. a leftover gotoContext after walkToExit
		// from old habibot code paths) for the same target.
		c.bridgeAutoEnteredContext = c.nextRegion
		c.enterContext(c.nextRegion)
		// Relay the changeContext to the client as well — habibot
		// uses it to clear its in-memory region state (noid map,
		// neighbors, etc.) so the next batch of `make` messages from
		// the new region populates a clean slate.
		c.writeJsonToClient(raw)
		return
	}

	if msg.Op != nil && *msg.Op == "ready" && c.waitingForAvatarContents {
		c.waitingForAvatarContents = false
		// Address the synthesized handshake to the *region*, not to
		// `ready.to`. The `ready` message's `to` field carries the
		// user-ref (e.g. user-foo-12345), but FINGER_IN_QUE and
		// I_AM_HERE are @JSONMethods on Region.java — sending them to
		// the user-ref makes Elko reply
		//   "no message handler method for verb 'FINGER_IN_QUE'"
		// on every region entry. c.regionRef was captured from the
		// `make you:true` that arrived earlier in this same session.
		to := c.regionRef
		// Synthesize the two messages the C64 would send after a
		// successful region unpack. These go back to Elko, not to
		// the client.
		if err := c.sendOpToElko(to, "FINGER_IN_QUE"); err != nil {
			c.log.Error().Err(err).Msg("Could not send synthesized FINGER_IN_QUE")
		}
		if err := c.sendOpToElko(to, "I_AM_HERE"); err != nil {
			c.log.Error().Err(err).Msg("Could not send synthesized I_AM_HERE")
		}
		// Don't relay the `ready` itself — the JS bridge swallows it
		// in this path too.
		return
	}

	// Catch-up interlock: hold an arriving avatar on the wire so the client neither draws nor
	// interacts with it until APPEARING_$ (mirrors Stratus regionproc set_bit; cleared
	// client-side). Hold the transiting avatar itself (you:true) and any avatar that arrives
	// after our make-storm (steady state); occupants present during the make-storm stay visible.
	if msg.Op != nil && *msg.Op == "make" && msg.Obj != nil && len(msg.Obj.Mods) > 0 {
		mod := msg.Obj.Mods[0]
		// Catch-up interlock: hold an avatar make INVISIBLE iff that avatar is currently
		// transiting (global latch) — covers our own region entry and any neighbor arrival. A
		// deghost (CORPORATE) is not a transit, so its corporeal re-make stays visible. The JSON
		// path forwards the raw elko bytes, so patch gr_state in place.
		if mod.Type != nil && *mod.Type == "Avatar" && c.bridge.transit.isTransiting(msg.Obj.Ref) {
			raw = holdAvatarRaw(raw, mod)
		}
	}
	c.writeJsonToClient(raw)
}

// invalidAvatarNameExit is the session-exit message a web client gets when
// its new avatar name is refused — the same shape as Elko's own forced exit
// ({"to":"session","op":"exit",...}), which clients already handle.
func invalidAvatarNameExit() []byte {
	raw, _ := json.Marshal(map[string]string{
		"to":      "session",
		"op":      "exit",
		"whycode": "badname",
		"why":     invalidAvatarNameWhy,
	})
	return raw
}

// refuseInvalidAvatarNameLocked ends a JSON-client session whose entercontext
// named a new avatar that validAvatarName refuses: tell the client why, then
// tear down WITHOUT relaying anything to Elko and without a silent reconnect.
// Caller holds stateMu; this takes only closeMutex (via closeChannels).
func (c *ClientSession) refuseInvalidAvatarNameLocked() {
	c.log.Warn().Str("user_ref", c.userRef).
		Msg("Refused new avatar name; ending session without relaying to Elko")
	c.writeJsonToClient(invalidAvatarNameExit())
	c.closeMutex.Lock()
	c.elkoForcedExit = true
	c.closeMutex.Unlock()
	// Same ordering as the client-read-error teardown in runJsonPassthrough:
	// flag teardown BEFORE closing elkoConn so elkoReader reads its unblock as
	// teardown, not as an Elko outage to recover from.
	c.closeChannels()
	_ = c.elkoConn.Close()
	go c.Close()
}

// writeJsonToClient writes a raw JSON line to the client connection
// followed by \n\n. Bypasses the Habitat-level escape that clientConn.Write
// applies (JSON clients don't use it).
func (c *ClientSession) writeJsonToClient(raw []byte) {
	if c.log.Trace().Enabled() {
		c.log.Trace().Bytes("msg", raw).Msg("->CLIENT JSON")
	}
	// Copy (never alias raw), then terminate. append sizes the buffer itself, so there is
	// no explicit len+2 capacity arithmetic for overflow checkers to flag.
	packet := append(append([]byte(nil), raw...), '\n', '\n')
	if _, err := c.clientConn.WriteRaw(packet); err != nil {
		// A write failure here means one of two things:
		//   1. Teardown is already in progress — Close() has flipped
		//      doneClosed and shut clientConn. The error is just a late
		//      Elko broadcast hitting a dead socket; demote to debug so
		//      it doesn't drown legitimate signal during shutdown.
		//   2. The client TCP died mid-session. Surface the error and
		//      kick off Close() so the Elko side gets torn down too.
		c.closeMutex.Lock()
		closing := c.doneClosed
		c.closeMutex.Unlock()
		if closing {
			c.log.Debug().Err(err).Msg("Skipping JSON write to closed client")
		} else {
			c.log.Error().Err(err).Msg("Error writing JSON to client")
			go c.Close()
		}
		return
	}
	observability.IncMessagesOut(c.ctx, observability.PeerAttr("client"))
}

func (c *ClientSession) handleInitialClientMessage(data []byte) {
	// Hacked Qlink bridge doesn't send QLink header but a user-string instead:
	// <user string>:<raw bytes of inbound Habitat packet>
	colonIndex := -1
	for i, curByte := range data {
		if curByte == ':' {
			colonIndex = i
			break
		}
	}
	if colonIndex == -1 {
		c.log.Error().Bytes("data", data).Msg("Received unknown initial client message")
		return
	}
	fullName := string(data[0:colonIndex])
	c.stateMu.Lock()
	c.packetPrefix = string(data[0 : colonIndex+1])
	err := c.ensureUserCreated(fullName)
	c.stateMu.Unlock()
	if err != nil {
		c.log.Error().Err(err).Msg("Could not ensure User created, bailing")
		go c.Close()
		return
	}
	// handleClientMessage acquires stateMu itself; do not hold the lock here
	// or we'll deadlock on the non-reentrant mutex.
	c.handleClientMessage(data)
}

func (c *ClientSession) sendImAliveReply() error {
	aliveReply := NewHabBuf(true, true, PHANTOM_REQUEST, REGION_NOID, uint8(IM_ALIVE))
	if c.hatcheryPending {
		if stateErr := c.sendHatcheryStateToHabiproxy("started"); stateErr != nil {
			c.log.Error().Err(stateErr).Str("user_ref", c.userRef).Msg("Could not notify habiproxy that original hatchery started")
		}
		aliveReply.AddInt(2)
		aliveReply.AddIntSlice(NewHatcheryCustomizationVector())
		return c.SendBuf(aliveReply, true)
	}
	aliveReply.AddInt(1)  // SUCCESS
	aliveReply.AddInt(48) // 0
	aliveReply.AddString("BAD DISK")
	return c.SendBuf(aliveReply, false)
}

func (c *ClientSession) sendCustomizeReply(success bool) error {
	reply := NewHabBuf(true, true, c.replySeq, REGION_NOID, uint8(CUSTOMIZE))
	if success {
		reply.AddInt(1)
	} else {
		reply.AddInt(0)
	}
	return c.SendBuf(reply, false)
}

func (c *ClientSession) handleHatcheryCustomize(args []byte) {
	appearance, ok := parseHatcheryAppearance(args)
	if !ok {
		c.log.Error().Int("arg_count", len(args)).Msg("Hatchery CUSTOMIZE payload too short")
		if err := c.sendCustomizeReply(false); err != nil {
			c.log.Error().Err(err).Msg("Could not send hatchery failure reply")
		}
		return
	}
	if err := c.finalizeHatchery(appearance); err != nil {
		c.log.Error().Err(err).Str("user_ref", c.userRef).Msg("Could not create hatchery user")
		if replyErr := c.sendCustomizeReply(false); replyErr != nil {
			c.log.Error().Err(replyErr).Msg("Could not send hatchery failure reply")
		}
		return
	}
	if err := c.sendCustomizeReply(true); err != nil {
		c.log.Error().Err(err).Msg("Could not send hatchery success reply")
	}
}

// finalizeHatchery turns the five appearance bytes into the user's real Avatar,
// the protocol-neutral core both the binary and JSON paths share: it creates the
// user (createUserWithAppearance), flips the hatchery flags, and tells habiproxy
// the docent handoff can proceed. Each caller sends its own protocol's reply.
// Callers hold stateMu (createUserWithAppearance writes Mongo under it, as the
// binary path always has).
func (c *ClientSession) finalizeHatchery(appearance hatcheryAppearance) error {
	if err := c.createUserWithAppearance(c.UserName, &appearance); err != nil {
		return err
	}
	c.hatcheryPending = false
	c.hatcheryCompleted = true
	if err := c.sendHatcheryStateToHabiproxy("completed"); err != nil {
		c.log.Error().Err(err).Str("user_ref", c.userRef).Msg("Could not notify habiproxy that original hatchery completed")
	}
	c.log.Info().
		Str("user_ref", c.userRef).
		Uint8("head_style", appearance.headStyle).
		Uint8("hair_pattern", appearance.hairPattern).
		Uint8("avatar_orientation", appearance.avatarOrientation).
		Msg("Created avatar from original hatchery customization")
	return nil
}

func (c *ClientSession) handleClientMessage(data []byte) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	observability.IncMessagesIn(c.ctx, observability.PeerAttr("client"))
	hMsg := Descape(data, len(c.packetPrefix)+8)
	if c.log.Debug().Enabled() {
		c.log.Debug().Bytes("hmsg", hMsg).Msg("<-CLIENT")
	}
	seq := hMsg[1] & 0x0F
	end := (hMsg[1] & 0x80) == 0x80
	start := (hMsg[1] & 0x20) == 0x20
	var noid uint8
	noid = 0
	if len(hMsg) > 2 {
		noid = hMsg[2]
	}
	var reqNum uint8
	reqNum = 0
	if len(hMsg) > 3 {
		reqNum = hMsg[3]
	}
	args := make([]byte, 0)
	if len(hMsg) > 4 {
		args = hMsg[4:]
	}
	if c.log.Trace().Enabled() {
		c.log.Trace().
			Uint8("seq", seq).
			Bool("start", start).
			Bool("end", end).
			Uint8("noid", noid).
			Uint8("req_num", reqNum).
			Bytes("args", args).
			Msg("client message")
	}
	if !c.connected {
		// SHORT CIRCUIT: Direct reply to client without server... It's too early to use this bridge at the object level.
		c.who = c.packetPrefix
		c.connected = true
		err := c.sendImAliveReply()
		if err != nil {
			c.log.Error().Err(err).Msg("Could not send IM_ALIVE reply")
		}
		return
	} else {
		if seq != PHANTOM_REQUEST {
			c.replySeq = uint8(seq)
		}
		if noid == REGION_NOID {
			if ServerMessage(reqNum) == I_QUIT {
				c.handleClientCrashReport(args)
				return
			}
			if ServerMessage(reqNum) == CUSTOMIZE && c.hatcheryPending {
				c.handleHatcheryCustomize(args)
				return
			}
			if ServerMessage(reqNum) == IM_ALIVE && c.hatcheryCompleted {
				if err := c.sendImAliveReply(); err != nil {
					c.log.Error().Err(err).Msg("Could not send post-hatchery IM_ALIVE reply")
				}
				return
			}
			if ServerMessage(reqNum) == DESCRIBE {
				// After a (re)connection, only the first request for a contents vector is valid.
				var context string
				if !c.nextRegionSet {
					if c.user != nil &&
						c.user.Mods[0].LastArrivedIn != nil &&
						len(*c.user.Mods[0].LastArrivedIn) > 0 {
						// If the Avatar was previously logged in, sends them to their last known context.
						context = *c.user.Mods[0].LastArrivedIn
						lastArrivedInClear := ""
						c.user.Mods[0].LastArrivedIn = &lastArrivedInClear
					} else {
						// Otherwise, sends them to the default context specified at runtime.
						context = c.bridge.Context
					}
				} else if len(c.nextRegion) > 0 {
					context = c.nextRegion
				} else {
					// Ignore this request, the client is hanging but a changecontext/immediate message is coming to fix this.
					return
				}
				if c.firstConnection {
					c.enterContextAfterRegionChecks(context)
				} else {
					c.enterContext(context)
				}
				return
			}
		}
	}

	// All special cases are resolved. If we get here, we wanted to send the message as-is to the server to handle.
	var obj = c.objects[noid]
	if obj == nil {
		c.log.Error().Uint8("noid", noid).Uint8("req_num", reqNum).
			Msg("Received client message for unknown noid")
		return
	}
	var op = "UNSUPPORTED"
	var ref = obj.Obj.Ref
	// Avatar-verb rerouting. The C64 client's action dispatch
	// occasionally targets a noid in the player's own pocket (often the
	// item visually occupying AVATAR_HAND) when the player actually
	// meant "me" — we've seen it for SPEAK/WALK via godtool (//h help,
	// HAND/give), and for POSTURE/WALK via the tokens-in-hand slot when
	// trying to PUT tokens into pocket. In every case the target noid
	// is owned by the session user (container == avatar noid) and the
	// reqNum maps to an Avatar verb that the target item's class table
	// knows nothing about — so without this rewrite we fall through to
	// UNSUPPORTED and drop the message, leaving the C64 deadlocked
	// waiting on a reply. Resolve the reqNum against the Avatar table
	// instead and retarget the message at the user's session-specific
	// avatar ref (c.ref is of the form `user-<name>-<sessionid>`,
	// which is what Elko's live object id is — the base `user-<name>`
	// ref won't resolve to an in-memory avatar).
	if clientMessage, found := obj.clientMessages[reqNum]; found {
		c.log.Debug().Str("op", clientMessage).Interface("obj", obj).Msg("dispatch")
		op = clientMessage
	} else if avatarOp, avFound := ObjectClientMessages["Avatar"][reqNum]; avFound &&
		len(c.ref) > 0 && c.Avatar != nil && c.Avatar.Noid != nil &&
		obj.container == uint8(*c.Avatar.Noid) {
		op = avatarOp
		ref = c.ref
		c.log.Debug().Str("op", op).Uint8("noid", noid).Str("avatar_ref", ref).
			Msg("Rewriting pocket op to avatar")
	}
	if op == "UNSUPPORTED" {
		c.log.Error().Uint8("req_num", reqNum).Str("ref", ref).Msg("Unsupported client message")
		return
	}
	var elkoMsg = &ElkoMessage{
		To: &ref,
		Op: &op,
	}

	if translator, found := Translators[op]; found {
		c.replyEncoder = translator.ToClient
		if translator.ToServer != nil {
			translator.ToServer(args, elkoMsg, c, start, end)
			if elkoMsg.SuppressReply != nil && *elkoMsg.SuppressReply {
				return
			}
		}
	}

	// Speech to an oracular object (ASK a fountain/crystal ball, WISH on a genie) → the
	// Discord oracle-requests relay. handleClientMessage holds stateMu, satisfying the
	// hook's Locked contract.
	if (op == "ASK" || op == "WISH") && elkoMsg.Text != nil {
		c.noteOracleAskLocked(op, ref, *elkoMsg.Text)
	}

	c.elkoSendChan <- &outboundElkoMessage{msg: elkoMsg}
}

func (c *ClientSession) enterContext(context string) {
	c.enterContextOnConn(context, 0)
}

// enterContextOnConn is enterContext with the entercontext message tied to one
// Elko connection (see outboundElkoMessage.connGen); 0 means any connection.
func (c *ClientSession) enterContextOnConn(context string, connGen uint64) {
	c.log.Debug().Str("context", context).Msg("Entering context")
	// This avatar is now TRANSITING into a region. Mark its global latch so every session holds
	// its makes INVISIBLE until it appears. Cleared on the region's `ready` (above). A deghost
	// (CORPORATE) does not call enterContext, so it is never marked — it stays visible.
	c.bridge.transit.mark(c.userRef)
	enterContextMsg := &ElkoMessage{
		To:      StringP("session"),
		Op:      StringP("entercontext"),
		Context: &context,
		User:    &c.userRef,
	}
	c.elkoSendChan <- &outboundElkoMessage{msg: enterContextMsg, connGen: connGen}
	if len(context) == 0 {
		c.replySeq = PHANTOM_REQUEST
	}
	c.initializeState(c.replySeq)
	c.nextRegion = ""
	c.nextRegionSet = true
	c.firstConnection = false
}

func (c *ClientSession) enterContextAfterRegionChecks(context string) {
	userRef := c.userRef
	modified := false
	user := &HabitatObject{}
	err := c.bridge.MongoCollection.
		FindOne(c.bridge.mongoCtx, bson.M{"ref": userRef}).
		Decode(user)
	if err != nil {
		c.log.Error().Err(err).Msg("Error during user lookup")
		return
	}
	if user.Mods[0].AmAGhost != nil && *user.Mods[0].AmAGhost {
		c.enterContext(context)
		return
	}
	cur, err := c.bridge.MongoCollection.
		Find(c.bridge.mongoCtx, bson.M{"ref": context})
	if err != nil {
		c.log.Error().Err(err).Msg("Error during region lookup")
		return
	}
	defer cur.Close(c.bridge.mongoCtx)
	if cur.Next(c.bridge.mongoCtx) {
		region := &HabitatObject{}
		err = cur.Decode(region)
		if err != nil {
			c.log.Error().Err(err).Msg("Error during region decode")
			return
		}
		if region.Mods[0].ShutdownSize != nil && *region.Mods[0].ShutdownSize > 8000 {
			// TODO Other tests go here, such as avatars, heads, and instances.
			c.log.Info().
				Str("user_ref", userRef).
				Uint64("region_heap", *region.Mods[0].ShutdownSize).
				Msg("Forcing user to ghost due to region heap")
			user.Mods[0].AmAGhost = BoolP(true)
			modified = true
		}
	} else {
		turf := ""
		if user.Mods[0].Turf != nil {
			turf = *user.Mods[0].Turf
		}
		c.log.Info().
			Str("context", context).
			Str("user_ref", userRef).
			Str("turf", turf).
			Msg("Unable to find last Region; redirecting to Turf")
		// Matches the original bridge: when the last Region is gone, force ghost as
		// well as redirecting to the user's Turf so they can re-enter safely.
		user.Mods[0].AmAGhost = BoolP(true)
		context = turf
		modified = true
	}
	if modified {
		// Targeted update: only the ghost flag changed. Whole-doc
		// writes would strip every Elko field the Go struct doesn't
		// model.
		if err := c.patchHabitatMod(user.Ref, bson.M{
			"mods.0.amAGhost": true,
		}); err != nil {
			c.log.Error().Err(err).Str("user_ref", user.Ref).Msg("Could not update user")
			return
		}
	}
	c.enterContext(context)
}

func (c *ClientSession) sendToClient(data []byte, split bool) error {
	if c.qlinkMode {
		// QLink mode still has to honor Habitat split-packet framing. The
		// C64's receive buffer is ~256 bytes and anything larger has to be
		// delivered as a sequence of Habitat packets carrying the
		// SPLIT_START / SPLIT_MIDDLE / SPLIT_END flags in seqByte[1].
		// A complex region's DESCRIBE can run 400+ bytes; sending that as
		// one QLink Action frame produces a Habitat NAK (type 0x25) and
		// the client freezes on "infinite region transfer".
		if !split || len(data) <= 4+MAX_PACKET_SIZE {
			return c.sendQLinkHabitatAction(data)
		}
		return c.sendSplitHabitatAction(data)
	}
	header := data[0:4]
	if split {
		payload := data[4:]
		for start := 0; start < len(payload); start += MAX_PACKET_SIZE {
			chunk := payload[start:]
			size := MinInt(MAX_PACKET_SIZE, len(chunk))
			seqByte := header[1] & SPLIT_MASK
			if start == 0 {
				seqByte |= SPLIT_START
			}
			seqByte |= SPLIT_MIDDLE
			if size == len(chunk) {
				seqByte |= SPLIT_END
			}
			header[1] = seqByte
			packet := make([]byte, 0)
			packet = append(packet, []byte(c.packetPrefix)...)
			packet = append(packet, header...)
			packet = append(packet, chunk[0:size]...)
			packet = append(packet, END_OF_MESSAGE)
			if c.log.Trace().Enabled() {
				c.log.Trace().Bytes("packet", packet).Msg("Sending split packet to client")
			}
			_, err := c.clientConn.Write(packet)
			if err != nil {
				return err
			}
		}
	} else {
		packet := make([]byte, 0)
		packet = append(packet, []byte(c.packetPrefix)...)
		packet = append(packet, data...)
		packet = append(packet, END_OF_MESSAGE)
		if c.log.Trace().Enabled() {
			c.log.Trace().Bytes("packet", packet).Msg("Sending packet to client")
		}
		_, err := c.clientConn.Write(packet)
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *ClientSession) SendBuf(buf *HabBuf, split bool) error {
	if c.log.Debug().Enabled() {
		c.log.Debug().Bool("split", split).Bytes("buf", buf.data).Msg("->CLIENT")
	}
	observability.IncMessagesOut(c.ctx, observability.PeerAttr("client"))
	return c.sendToClient(buf.Data(), split)
}

func (c *ClientSession) Start() {
	c.wg.Add(1)
	go c.Run()
}

func (c *ClientSession) Close() {
	// Defensive: if this session dies mid-transit (before its APPEARING_$ cleared the latch),
	// release its global transit entry so the avatar isn't held invisible to others forever.
	if c.bridge != nil && c.bridge.transit != nil {
		c.bridge.transit.clear(c.userRef)
	}
	// Stamp the presence debounce clock (idempotently — Close can run more than once) so a
	// reconnect within the window stays silent. Unlocked userRef/UserName reads mirror the
	// transit.clear above; never posted, history-only.
	c.closeMutex.Lock()
	presenceNoted := c.presenceClosed
	c.presenceClosed = true
	c.closeMutex.Unlock()
	if !presenceNoted && c.bridge != nil && c.bridge.presence != nil {
		c.bridge.presence.noteDisconnect(c.userRef, c.UserName, c.jsonPassthrough, c.RealClientAddr())
	}
	// Flip the done flags first so other goroutines (notably
	// writeJsonToClient) can distinguish a teardown-time write failure
	// from a mid-session one. closeChannels also signals elkoWriter via
	// its select, which lets it exit without depending on conn close.
	c.closeChannels()
	// Read under closeMutex: recovery may be swapping elkoConn right now. If
	// it swaps after this, connectToElko sees doneClosed and closes the new one.
	c.closeMutex.Lock()
	elkoConn := c.elkoConn
	c.closeMutex.Unlock()
	if elkoConn != nil {
		_ = elkoConn.Close()
	}
	if c.clientConn != nil {
		_ = c.clientConn.Close()
	}
	c.wg.Wait()
	c.log.Info().Msg("ClientSession closed.")
	if c.span != nil {
		c.span.End()
	}
	go c.bridge.RemoveSession(c)
}

// handleClientCrashReport processes a MESSAGE_I_QUIT from the C64 client.
// The classic client sends 1 byte (error_number only). The extended U64
// client sends 12 bytes of diagnostic state. The bridge distinguishes
// them by arg count — no protocol negotiation needed.
func (c *ClientSession) handleClientCrashReport(args []byte) {
	if len(args) == 0 {
		c.log.Error().Msg("Client crash report with empty payload")
		observability.IncClientCrashes(c.ctx)
		go c.Close()
		return
	}
	ev := c.log.Error().Uint8("error_number", args[0])
	isExtended := len(args) >= 6

	if isExtended {
		ev = ev.
			Uint8("reg_a", args[1]).
			Uint8("me_noid", args[2]).
			Uint8("heartbeat", args[3]).
			Uint8("seqout", args[4]).
			Uint8("initst", args[5])
	}
	ev.Bool("extended", isExtended).Msg("Client crash report")

	observability.IncClientCrashes(c.ctx)
	if c.span != nil {
		attrs := []trace.EventOption{
			trace.WithAttributes(
				observability.AvatarAttr(c.UserName),
				attribute.Int("error_number", int(args[0])),
			),
		}
		c.span.AddEvent("client.crash", attrs...)
	}

	if !isExtended {
		// Classic client exits to QLink swap screen — session is over.
		go c.Close()
		return
	}
	// Extended client: keep the session alive. The C64 will attempt
	// reconnection by sending a fresh MESSAGE_describe, which triggers
	// the normal enterContext flow. Reset session state so the next
	// DESCRIBE is treated as a fresh login.
	c.log.Info().Msg("Extended client crash — keeping session alive for reconnection")
	c.connected = false
	c.initializeState(c.replySeq)
}

func (c *ClientSession) Vectorize(
	newObj *HabitatObject, containerRef string) *HabBuf {
	o := &ElkoMessage{Obj: newObj}
	err := c.unpackHabitatObject(o, containerRef)
	if err != nil {
		c.log.Error().Err(err).Interface("obj", o).
			Msg("Could not unpack object during vectorization")
		return nil
	}
	buf := NewHabBufEmpty()
	buf.AddInt(*o.Noid)
	buf.AddInt(o.classNumber)
	buf.AddInt(0)
	EncodeElkoModState(o.mod, o.container, buf)
	buf.AddInt(0)
	return buf
}

func NewClientSession(b *Bridge, c *ClientConnection) *ClientSession {
	id := strconv.FormatUint(atomic.AddUint64(&nextSessionID, 1), 10)
	remoteAddr := c.RemoteAddr().String()
	// Bind ip + session_id immediately. The avatar field is empty until
	// the first make-with-you arrives, at which point bindAvatar
	// re-derives the logger to include it.
	sessionLogger := log.With().
		Str("ip", remoteAddr).
		Str("session_id", id).
		Logger()
	// Start the per-session root span. The trace.Span returned is a noop
	// when OTel is disabled, so this is free in the default config. The
	// session_id and ip attributes pin the span to its log lines for
	// cross-referencing in Grafana Cloud.
	sessionCtx, span := observability.Tracer.Start(
		context.Background(),
		"session",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			observability.SessionIDAttr(id),
			observability.IPAttr(remoteAddr),
		),
	)
	session := &ClientSession{
		NoidClassList:            []uint8{},
		NoidContents:             make(map[uint8][]uint8),
		RefToNoid:                make(map[string]uint8),
		bridge:                   b,
		clientConn:               c,
		clientReader:             bufio.NewReader(c),
		ctx:                      sessionCtx,
		span:                     span,
		elkoDone:                 make(chan struct{}),
		elkoSendChan:             make(chan *outboundElkoMessage, MaxClientMessages),
		firstConnection:          true,
		log:                      sessionLogger,
		sessionID:                id,
		objects:                  make(map[uint8]*ElkoMessage),
		done:                     make(chan struct{}),
		qlinkMode:                b.QLinkMode,
		qlinkInSeq:               QLinkSeqLow,
		qlinkOutSeq:              QLinkSeqLow,
		snapshotReq:              make(chan chan *SessionSnapshot, 1),
		waitingForAvatar:         true,
		waitingForAvatarContents: false,
	}
	session.contentsVector = NewContentsVector(session, nil, &REGION_NOID, nil, nil)
	return session
}

// Snapshot captures the session's serializable state for a graceful
// restart handoff. Must be called while the session is quiesced (no
// goroutines actively processing messages). The caller is responsible
// for extracting fd indices from the returned snapshot and matching
// them to the ExtraFiles slice.
func (c *ClientSession) Snapshot() *SessionSnapshot {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.qlinkMu.Lock()
	defer c.qlinkMu.Unlock()

	snap := &SessionSnapshot{
		SessionID:         c.sessionID,
		UserName:          c.UserName,
		UserRef:           c.userRef,
		RegionRef:         c.regionRef,
		Ref:               c.ref,
		Who:               c.who,
		RealClientAddr:    c.realClientAddr,
		PacketPrefix:      c.packetPrefix,
		Connected:         c.connected,
		FirstConnection:   c.firstConnection,
		HatcheryPending:   c.hatcheryPending,
		HatcheryCompleted: c.hatcheryCompleted,
		JsonPassthrough:   c.jsonPassthrough,
		QLinkMode:         c.qlinkMode,
		Online:            c.Online,
		PresenceAnnounced: c.presenceAnnounced,
		PresenceHidden:    c.presenceHidden,
		QLinkInSeq:        c.qlinkInSeq,
		QLinkOutSeq:       c.qlinkOutSeq,
		ReplySeq:          c.replySeq,
		Avatar:            c.Avatar,
		AvatarNoid:        c.avatarNoid,
		ObjectNoidOrder:   c.objectNoidOrder,
		NoidClassList:     c.NoidClassList,
		NoidContents:      noidContentsToStringKeys(c.NoidContents),
		NextRegion:        c.nextRegion,
		NextRegionSet:     c.nextRegionSet,

		WaitingForAvatar:         c.waitingForAvatar,
		WaitingForAvatarContents: c.waitingForAvatarContents,
		User:                     c.user,
		LargeRequestCache:        c.largeRequestCache,

		DataRate: c.bridge.DataRate,
	}

	// Copy RefToNoid
	snap.RefToNoid = make(map[string]uint8, len(c.RefToNoid))
	for k, v := range c.RefToNoid {
		snap.RefToNoid[k] = v
	}

	// Copy objects
	for noid, msg := range c.objects {
		snap.Objects = append(snap.Objects, ObjectSnapshot{
			Noid:      noid,
			Message:   msg,
			Container: msg.container,
		})
	}

	// Drain any buffered data from the clientReader so the child
	// process doesn't lose mid-frame bytes.
	if c.clientReader != nil {
		n := c.clientReader.Buffered()
		if n > 0 {
			buf, _ := c.clientReader.Peek(n)
			snap.BufferedClientData = make([]byte, len(buf))
			copy(snap.BufferedClientData, buf)
		}
	}

	return snap
}

// RestoreSession reconstructs a ClientSession from a snapshot and
// inherited file descriptors. The returned session has its goroutines
// started and is ready to process messages.
func RestoreSession(b *Bridge, snap *SessionSnapshot, clientConn net.Conn, elkoConn net.Conn) *ClientSession {
	cc := NewClientConnectionWithRate(clientConn, snap.DataRate)
	sess := &ClientSession{
		Avatar:        snap.Avatar,
		Online:        snap.Online,
		NoidClassList: snap.NoidClassList,
		NoidContents:  stringKeysToNoidContents(snap.NoidContents),
		RefToNoid:     snap.RefToNoid,
		UserName:      snap.UserName,

		avatarNoid:               snap.AvatarNoid,
		bridge:                   b,
		qlinkMode:                snap.QLinkMode,
		qlinkInSeq:               snap.QLinkInSeq,
		qlinkOutSeq:              snap.QLinkOutSeq,
		clientConn:               cc,
		connected:                snap.Connected,
		ctx:                      context.Background(),
		done:                     make(chan struct{}),
		elkoConn:                 elkoConn,
		elkoDone:                 make(chan struct{}),
		elkoSendChan:             make(chan *outboundElkoMessage, MaxClientMessages),
		snapshotReq:              make(chan chan *SessionSnapshot, 1),
		firstConnection:          snap.FirstConnection,
		hatcheryPending:          snap.HatcheryPending,
		hatcheryCompleted:        snap.HatcheryCompleted,
		jsonPassthrough:          snap.JsonPassthrough,
		largeRequestCache:        snap.LargeRequestCache,
		presenceAnnounced:        snap.PresenceAnnounced,
		presenceHidden:           snap.PresenceHidden,
		nextRegion:               snap.NextRegion,
		nextRegionSet:            snap.NextRegionSet,
		sessionID:                snap.SessionID,
		objects:                  make(map[uint8]*ElkoMessage),
		objectNoidOrder:          snap.ObjectNoidOrder,
		packetPrefix:             snap.PacketPrefix,
		ref:                      snap.Ref,
		regionRef:                snap.RegionRef,
		replySeq:                 snap.ReplySeq,
		user:                     snap.User,
		userRef:                  snap.UserRef,
		waitingForAvatar:         snap.WaitingForAvatar,
		waitingForAvatarContents: snap.WaitingForAvatarContents,
		who:                      snap.Who,
		realClientAddr:           snap.RealClientAddr,
	}

	// Rebuild the clientReader, prepending any buffered data that was
	// in-flight at snapshot time.
	if len(snap.BufferedClientData) > 0 {
		sess.clientReader = bufio.NewReader(io.MultiReader(
			bytes.NewReader(snap.BufferedClientData), cc))
	} else {
		sess.clientReader = bufio.NewReader(cc)
	}

	// Rebuild objects map from snapshots, including the derived fields
	// (className, classNumber, clientMessages, mod, ref) that live in
	// unexported ElkoMessage fields and aren't captured by JSON.
	for _, objSnap := range snap.Objects {
		msg := objSnap.Message
		msg.container = objSnap.Container
		if msg.Obj != nil && len(msg.Obj.Mods) > 0 {
			mod := msg.Obj.Mods[0]
			msg.mod = mod
			msg.ref = msg.Obj.Ref
			if mod.Type != nil {
				msg.className = *mod.Type
				if cn, ok := ClassNameToId[*mod.Type]; ok {
					msg.classNumber = cn
				}
				if cm, ok := ObjectClientMessages[*mod.Type]; ok {
					msg.clientMessages = cm
				}
			}
		}
		sess.objects[objSnap.Noid] = msg
	}

	// Rebuild derived fields
	sess.contentsVector = NewContentsVector(sess, nil, &REGION_NOID, nil, nil)

	// Post-restore noid reconciliation. The client already holds a
	// CONTENTS vector from the parent process using the noids in
	// snap.RefToNoid; Elko (on its fresh TCP) will re-allocate noids
	// independently when we re-enter the region. We stash a private copy
	// of the saved map so it survives initializeState()'s wipe, and arm
	// the per-message rewrite path. See ClientSession.restoredSession
	// docs for the full rationale.
	sess.restoredSession = true
	sess.savedRefToNoid = make(map[string]uint8, len(snap.RefToNoid))
	for ref, noid := range snap.RefToNoid {
		sess.savedRefToNoid[ref] = noid
	}
	sess.restoreElkoToSaved = make(map[uint8]uint8)

	// Set up the session logger directly instead of calling bindAvatar,
	// which would go through TableKey() → RemoteAddr(). The inherited
	// conn's RemoteAddr is valid but we can build the logger from the
	// snapshot's known values.
	remoteAddr := "unknown"
	if clientConn != nil && clientConn.RemoteAddr() != nil {
		remoteAddr = clientConn.RemoteAddr().String()
	}
	if snap.RealClientAddr != "" {
		remoteAddr = snap.RealClientAddr
	}
	sess.log = log.With().
		Str("ip", remoteAddr).
		Str("session_id", snap.SessionID).
		Str("avatar", snap.UserName).
		Logger()

	return sess
}

// StartRestored launches the session's goroutines for a restored session
// that already has established client and elko connections. Unlike Start()
// + Run(), this skips protocol detection and Elko connect — both sockets
// are already live from the parent process.
func (c *ClientSession) StartRestored() {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()

		c.log.Info().
			Bool("qlink", c.qlinkMode).
			Bool("json", c.jsonPassthrough).
			Str("client_addr", c.clientConn.RemoteAddr().String()).
			Msg("StartRestored: launching goroutines")

		// Start Elko reader/writer goroutines on the inherited connection.
		c.wg.Add(2)
		c.elkoWg.Add(2)
		readerReady := make(chan struct{}, 1)
		writerReady := make(chan struct{}, 1)
		go c.elkoReader(readerReady)
		go c.elkoWriter(writerReady)
		<-readerReady
		<-writerReady

		c.log.Info().Msg("StartRestored: elko goroutines ready")

		// The Elko connection is fresh (not TCP_REPAIR'd). Re-enter the
		// same context so Elko knows we're here. We've armed
		// c.restoredSession + c.savedRefToNoid in RestoreSession; the
		// post-restore make storm rewrites elko's fresh noids back to
		// the saved client noids in unpackHabitatObject, and the eventual
		// `ready` handler suppresses the second CONTENTS Send so the
		// client keeps its existing noid table intact. Without this
		// dance the C64 would receive two CONTENTS payloads with
		// inconsistent noid maps and render garbage sprites from the
		// previous region (issue #499).
		if c.regionRef != "" {
			c.log.Info().Str("context", c.regionRef).Msg("StartRestored: re-entering context on fresh Elko conn")
			c.enterContext(c.regionRef)
		}

		c.log.Info().Msg("StartRestored: entering read loop")

		// Enter the appropriate read loop based on session type.
		if c.jsonPassthrough {
			c.runJsonPassthrough()
			return
		}
		if c.qlinkMode {
			c.qlinkFrameLoop()
			return
		}
		// Legacy colon-prefix binary
		for {
			data, err := c.nextClientMsg()
			if err != nil || data == nil {
				return
			}
			c.handleClientMessage(data)
		}
	}()
}
