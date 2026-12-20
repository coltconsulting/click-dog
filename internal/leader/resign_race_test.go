package leader

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-zookeeper/zk"
)

// offlineConn returns a real Keeper client that never connects, so Resign can
// run in a unit test.
func offlineConn(t *testing.T) *zk.Conn {
	t.Helper()
	dialer := func(string, string, time.Duration) (net.Conn, error) {
		return nil, errors.New("offline")
	}
	conn, _, err := zk.Connect([]string{"127.0.0.1:1"}, time.Second,
		zk.WithDialer(dialer), zk.WithLogger(keeperClientLogger{}))
	if err != nil {
		t.Fatalf("zk.Connect: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// TestApplyCandidates_IgnoresListReadBeforeResign replays the interleaving
// behind a flaky three-node integration test: checkLeadership read the
// candidate list, Resign ran, and the old list then promoted the resigned
// instance for good.
func TestApplyCandidates_IgnoresListReadBeforeResign(t *testing.T) {
	const seq = "_c_guid-candidate-0000000001"
	promoted, demoted := 0, 0
	le := &LeaderElection{
		conn:       offlineConn(t),
		mySeq:      seq, // myNode stays empty: there is no Keeper to delete it from
		onPromoted: func() { promoted++ },
		onDemoted:  func() { demoted++ },
	}

	if err := le.applyCandidates([]string{seq}); err != nil {
		t.Fatalf("applyCandidates: %v", err)
	}
	if !le.IsLeader() || promoted != 1 {
		t.Fatalf("before Resign: IsLeader()=%v promoted=%d, want true and 1", le.IsLeader(), promoted)
	}

	inFlight := []string{seq} // read while this instance was still a candidate
	if err := le.Resign(); err != nil {
		t.Fatalf("Resign: %v", err)
	}
	if err := le.applyCandidates(inFlight); err != nil {
		t.Fatalf("applyCandidates after Resign: %v", err)
	}

	if le.IsLeader() {
		t.Error("a candidate list read before Resign made the resigned instance leader")
	}
	if promoted != 1 || demoted != 1 {
		t.Errorf("promoted=%d demoted=%d, want 1 and 1", promoted, demoted)
	}
	if got := le.Epoch(); got != 1 {
		t.Errorf("Epoch()=%d, want 1", got)
	}
}

// TestResign_RacesLeadershipChanges runs Resign against the state changes the
// Run loop makes. A change must check closed and take effect under one hold of
// le.mu: releasing the lock in between lets a Resign in, and the resigned
// instance then leads for good. Each round is one chance to hit that window.
func TestResign_RacesLeadershipChanges(t *testing.T) {
	const (
		peer = "candidate-0000000001"
		self = "candidate-0000000002"
	)
	conn := offlineConn(t)
	conn.Close() // Resign closes it again in every round, which does nothing

	for round := range 3000 {
		// Both callbacks run with le.mu held, so the race detector reports this
		// slice if one ever runs without it.
		var calls []string
		le := &LeaderElection{
			conn:       conn,
			mySeq:      self,
			onPromoted: func() { calls = append(calls, "promoted") },
			onDemoted:  func() { calls = append(calls, "demoted") },
		}

		var wg sync.WaitGroup
		wg.Go(func() {
			for range 3 {
				_ = le.applyCandidates([]string{self})
				_ = le.applyCandidates([]string{peer, self})
				_ = le.applyCandidates([]string{self})
				if le.dropCandidate() {
					le.mu.Lock()
					le.mySeq = self // rejoin
					le.mu.Unlock()
				}
			}
		})
		wg.Go(func() { _ = le.Resign() })
		wg.Wait()

		if le.IsLeader() {
			t.Fatalf("round %d: the resigned instance still leads (callbacks: %v)", round, calls)
		}
		for i, call := range calls {
			want := "promoted"
			if i%2 == 1 {
				want = "demoted"
			}
			if call != want {
				t.Fatalf("round %d: callback %d was %s, want %s (all: %v)", round, i, call, want, calls)
			}
		}
		if len(calls)%2 != 0 {
			t.Fatalf("round %d: a promotion has no demotion (callbacks: %v)", round, calls)
		}
	}
}

// TestReconnect_RefusesAfterResign covers a Resign that lands after the rejoin
// loop last saw the election open. Reconnecting then would put a resigned
// instance back in the election.
func TestReconnect_RefusesAfterResign(t *testing.T) {
	conn := offlineConn(t)
	le := &LeaderElection{conn: conn}
	// A reconnect that wrongly goes ahead must not reach a real Keeper.
	le.config.Hosts = []string{"127.0.0.1:1"}
	if err := le.Resign(); err != nil {
		t.Fatalf("Resign: %v", err)
	}

	le.mu.Lock()
	err := le.reconnect()
	got := le.conn
	le.mu.Unlock()

	if got != conn {
		got.Close()
		t.Error("reconnect replaced the connection after Resign")
	}
	if !errors.Is(err, errResigned) {
		t.Errorf("reconnect after Resign returned %v, want errResigned", err)
	}
}

// TestDropCandidate_LeavesResignedStateAlone keeps the export gate in standby
// during teardown: Resign leaves myNode set so Joined() stays true.
func TestDropCandidate_LeavesResignedStateAlone(t *testing.T) {
	le := &LeaderElection{myNode: "/click-dog/election/candidate-0000000001", closed: true}

	if le.dropCandidate() {
		t.Error("dropCandidate must return false after Resign")
	}
	if !le.Joined() {
		t.Error("dropCandidate cleared the candidate after Resign, which opens the export gate")
	}
}
