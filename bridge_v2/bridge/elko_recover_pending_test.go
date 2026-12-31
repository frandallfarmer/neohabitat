package bridge

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// Coverage for an Elko connection that drops while silent recovery is still
// running (see recoverElkoConnection). The waits below only bound how long a
// test may take; the code under test uses no timers for this.

// scriptedElko runs handle on each accepted connection, numbered from 1 (1 is
// the session's initial connection), and closes it when handle returns.
type scriptedElko struct {
	ln      net.Listener
	mu      sync.Mutex
	accepts int
}

func newScriptedElko(t *testing.T, handle func(n int, conn net.Conn)) *scriptedElko {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	e := &scriptedElko{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			e.mu.Lock()
			e.accepts++
			n := e.accepts
			e.mu.Unlock()
			go func() {
				defer conn.Close()
				handle(n, conn)
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return e
}

func (e *scriptedElko) addr() string { return e.ln.Addr().String() }

func (e *scriptedElko) acceptCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.accepts
}

// nextElkoOp reads the next message the bridge sent, or nil once the
// connection ends.
func nextElkoOp(r *bufio.Reader) *ElkoMessage {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		msg := &ElkoMessage{}
		if json.Unmarshal([]byte(line), msg) == nil && msg.Op != nil {
			return msg
		}
	}
}

// sendArrival answers an entercontext as Elko does when the avatar arrives.
func sendArrival(conn net.Conn, region string) {
	_, _ = conn.Write([]byte(`{"to":"` + region + `","op":"make","you":true}` + "\n\n"))
}

func sessionPresent(sess *ClientSession) bool {
	sess.bridge.sessionsMutex.Lock()
	defer sess.bridge.sessionsMutex.Unlock()
	_, present := sess.bridge.Sessions[sess.TableKey()]
	return present
}

func clientClosed(rc *recordingConn) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.closed
}

func recoveryRunning(sess *ClientSession) bool {
	sess.closeMutex.Lock()
	defer sess.closeMutex.Unlock()
	return sess.elkoRecovering
}

func unprovenReconnects(sess *ClientSession) int {
	sess.stateMu.Lock()
	defer sess.stateMu.Unlock()
	return sess.elkoUnprovenReconnects
}

// The stranded-bots outage: while the Elko container restarts, Docker's proxy
// accepts every connection and closes it at once. The session must not be left
// idle; after the cap it is closed so the client reconnects.
func TestRecover_AcceptThenCloseIsClosedAtCap(t *testing.T) {
	elko := newScriptedElko(t, func(n int, conn net.Conn) {})
	sess, clientRC := recoverTestSession(t, elko.addr(), "context-Downtown_5f")

	waitForRecoveryCondition(t, 10*time.Second, "session closed at the cap", func() bool {
		return !sessionPresent(sess) && clientClosed(clientRC)
	})
	// One initial connection plus one per allowed pass.
	want := 1 + maxUnprovenElkoReconnects
	waitForRecoveryCondition(t, 2*time.Second, "all dials accepted", func() bool {
		return elko.acceptCount() >= want
	})
	if got := elko.acceptCount(); got != want {
		t.Errorf("dialed Elko %d times, want %d", got, want)
	}
}

// Same start, but Elko comes back before the cap. The session must recover,
// enter the region it was heading for (not the old one), and do so only once.
func TestRecover_AcceptThenCloseRecoversWhenElkoReturns(t *testing.T) {
	const goodConn = 5
	drop := make(chan struct{})
	entered := make(chan []string, 1)
	elko := newScriptedElko(t, func(n int, conn net.Conn) {
		if n == 1 {
			<-drop
			return
		}
		if n < goodConn {
			return
		}
		var seen []string
		r := bufio.NewReader(conn)
		for msg := nextElkoOp(r); msg != nil; msg = nextElkoOp(r) {
			switch *msg.Op {
			case "entercontext":
				seen = append(seen, *msg.Context)
				sendArrival(conn, *msg.Context)
			case "MARKER":
				entered <- seen
			}
		}
	})
	sess, clientRC := recoverTestSession(t, elko.addr(), "context-Downtown_5f")
	defer sess.Close()
	sess.stateMu.Lock()
	sess.nextRegion = "context-Downtown_6f"
	sess.stateMu.Unlock()
	close(drop)

	waitForRecoveryCondition(t, 10*time.Second, "avatar back in region", func() bool {
		return elko.acceptCount() >= goodConn && unprovenReconnects(sess) == 0 && !recoveryRunning(sess)
	})
	// The marker follows everything recovery queued, so the list is complete.
	if err := sess.sendRawToElko([]byte(`{"to":"session","op":"MARKER"}`)); err != nil {
		t.Fatalf("send on recovered connection: %v", err)
	}
	select {
	case got := <-entered:
		if len(got) != 1 || got[0] != "context-Downtown_6f" {
			t.Errorf("entered %v, want exactly one entry to context-Downtown_6f", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recovered connection is not carrying messages")
	}
	if got := elko.acceptCount(); got != goodConn {
		t.Errorf("dialed Elko %d times, want %d", got, goodConn)
	}
	if !sessionPresent(sess) || clientClosed(clientRC) {
		t.Error("session should have survived the recovery")
	}
}

// Drops that follow a successful region entry are not consecutive failures and
// must never add up to the cap.
func TestRecover_HealthyConnectionResetsCap(t *testing.T) {
	const lastConn = 2 + 2*maxUnprovenElkoReconnects
	drop := make(chan struct{})
	elko := newScriptedElko(t, func(n int, conn net.Conn) {
		if n == 1 {
			<-drop
			return
		}
		r := bufio.NewReader(conn)
		for msg := nextElkoOp(r); msg != nil; msg = nextElkoOp(r) {
			if *msg.Op == "entercontext" {
				sendArrival(conn, *msg.Context)
				if n < lastConn {
					return
				}
			}
		}
	})
	sess, clientRC := recoverTestSession(t, elko.addr(), "context-Downtown_5f")
	defer sess.Close()
	close(drop)

	waitForRecoveryCondition(t, 10*time.Second, "recovery past the cap", func() bool {
		return elko.acceptCount() >= lastConn && unprovenReconnects(sess) == 0 && !recoveryRunning(sess)
	})
	if !sessionPresent(sess) || clientClosed(clientRC) {
		t.Error("session closed although every connection was healthy")
	}
}

// A client whose first entry was lost has no region to re-enter. Reconnecting
// silently would leave it waiting forever, so it must be closed.
func TestRecover_ClosesWhenFirstEntryWasLost(t *testing.T) {
	elko := newFakeElkoListener(t)
	sess, clientRC := recoverTestSession(t, elko.addr(), "")
	waitForRecoveryCondition(t, 2*time.Second, "initial dial", func() bool {
		return elko.acceptedCount() >= 1
	})
	elko.closeAllAccepted()
	waitForRecoveryCondition(t, 5*time.Second, "session closed", func() bool {
		return !sessionPresent(sess) && clientClosed(clientRC)
	})
}

// The guard itself: what happens to a request made during a recovery.
func TestRecover_RequestDuringRecovery(t *testing.T) {
	elko := newFakeElkoListener(t)
	sess, _ := recoverTestSession(t, elko.addr(), "context-Downtown_5f")
	defer sess.Close()

	setState := func(recovering, forcedExit bool) {
		sess.closeMutex.Lock()
		defer sess.closeMutex.Unlock()
		sess.elkoConnGen = 7
		sess.elkoRecovering = recovering
		sess.elkoForcedExit = forcedExit
	}
	// request reports whether the call left a pending pass, and clears it.
	request := func(connGen uint64) bool {
		sess.recoverElkoConnection(connGen)
		sess.closeMutex.Lock()
		defer sess.closeMutex.Unlock()
		pending := sess.elkoRecoveryPending
		sess.elkoRecoveryPending = false
		return pending
	}

	setState(true, false)
	if !request(7) {
		t.Error("drop of the current connection during a recovery was lost")
	}
	if request(6) {
		t.Error("late report about a replaced connection should be ignored")
	}
	setState(true, true)
	if request(7) {
		t.Error("no recovery may be requested after a forced exit")
	}

	// No recovery running: a stale report must not replace the connection.
	setState(false, false)
	sess.recoverElkoConnection(6)
	if connGen, _, _ := sess.elkoConnState(); connGen != 7 {
		t.Errorf("stale report started a recovery (generation %d, want 7)", connGen)
	}
}
