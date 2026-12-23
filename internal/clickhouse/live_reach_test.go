package clickhouse

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coltconsulting/click-dog/internal/clicklog"
)

// captureWarns routes clicklog warnings into a buffer for the test.
func captureWarns(t *testing.T) *bytes.Buffer {
	t.Helper()
	if err := clicklog.InitLogger("warn", "", "text", 0, 0); err != nil {
		t.Fatalf("InitLogger: %v", err)
	}
	t.Cleanup(clicklog.CloseLogger)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// TestFetchLiveSpans_ReportsRowsBehindTheRetryReach drives a collector outage
// longer than the retry reach. The walk resumes at the oldest row it can still
// read, and the rows between where it last read and that floor are lost by
// design; each stretch of lost time must be named in one warning, and a walk
// back inside its reach must warn no more. The last delivered fetch reached
// the head at 20s, so everything that settled by 5s was read, past the
// watermark at 1s. A host clock behind the server's, within the slack, gives
// the same ranges.
func TestFetchLiveSpans_ReportsRowsBehindTheRetryReach(t *testing.T) {
	const lookback = 40 * time.Second // reach: 3 x 40s + the 15s settle = 135s
	for _, skew := range []time.Duration{0, 20 * time.Second} {
		t.Run(fmt.Sprintf("host clock %s behind", skew), func(t *testing.T) {
			buf := captureWarns(t)
			l, reader := newLiveSpanLog(t)
			reader.now = func() time.Time { return time.UnixMicro(int64(l.nowUs)).Add(-skew) }
			l.add(testTraceID(1), 1, seconds(1), 0)
			l.add(testTraceID(2), 1, seconds(30), 0)
			l.add(testTraceID(3), 1, seconds(200), 0)
			fetch := func(now float64) {
				t.Helper()
				l.nowUs = seconds(now)
				if _, err := reader.FetchLiveSpans(context.Background(), 1, lookback, 100, FetchOpts{}); err != nil {
					t.Fatalf("FetchLiveSpans at %.0fs: %v", now, err)
				}
			}

			fetch(20)
			reader.CommitLiveSpans() // delivered the trace at 1s and reached the head
			if buf.Len() != 0 {
				t.Fatalf("healthy fetch warned:\n%s", buf)
			}

			// The collector is down from here: no fetch commits.
			fetch(150)
			if got := buf.String(); !strings.Contains(got, "span-log rows that finished from 1970-01-01T00:00:05Z to 1970-01-01T00:00:15Z can no longer be read") {
				t.Fatalf("first fetch past the reach = %q, want the 5s-15s range named", got)
			}
			buf.Reset()

			fetch(300)
			if got := buf.String(); !strings.Contains(got, "from 1970-01-01T00:00:15Z to 1970-01-01T00:02:45Z") {
				t.Fatalf("later fetch = %q, want only the newly unreadable 15s-165s range", got)
			}
			buf.Reset()

			fetch(300)
			if buf.Len() != 0 {
				t.Fatalf("a range already reported was reported again:\n%s", buf)
			}

			// The collector is back: the walk delivers the trace at 200s and
			// is inside its reach again.
			reader.CommitLiveSpans()
			reads := l.serverTimeReads
			fetch(330)
			if buf.Len() != 0 {
				t.Fatalf("a walk back inside its reach warned:\n%s", buf)
			}
			if l.serverTimeReads != reads {
				t.Errorf("a walk back inside its reach read the server clock")
			}
		})
	}
}

// TestFetchLiveSpans_QuietSpanLogIsNotALoss pins the false alarm release review
// found: one trace delivered, then nothing qualifying for minutes. The
// watermark stays at that trace while every fetch reads up to the head, so
// nothing is behind the reach. No warning may fire and the server's clock is
// not read.
func TestFetchLiveSpans_QuietSpanLogIsNotALoss(t *testing.T) {
	buf := captureWarns(t)
	l, reader := newLiveSpanLog(t)
	l.add(testTraceID(1), 1, seconds(1), 0)
	for now := 20.0; now <= 600; now += 30 {
		l.nowUs = seconds(now)
		if _, err := reader.FetchLiveSpans(context.Background(), 1, 40*time.Second, 100, FetchOpts{}); err != nil {
			t.Fatalf("FetchLiveSpans at %.0fs: %v", now, err)
		}
		reader.CommitLiveSpans()
	}
	if buf.Len() != 0 {
		t.Errorf("a quiet span log was reported as lost:\n%s", buf)
	}
	if l.serverTimeReads != 0 {
		t.Errorf("server clock reads = %d, want 0 on a quiet span log", l.serverTimeReads)
	}
}

// TestFetchLiveSpans_OutageAfterAQuietSpellNamesOnlyUnreadTime pins where the
// reported range starts after a quiet spell: at the settle before the last
// delivered fetch that reached the head, not at the old watermark.
func TestFetchLiveSpans_OutageAfterAQuietSpellNamesOnlyUnreadTime(t *testing.T) {
	buf := captureWarns(t)
	l, reader := newLiveSpanLog(t)
	l.add(testTraceID(1), 1, seconds(1), 0)
	l.add(testTraceID(2), 1, seconds(400), 0)
	fetch := func(now float64) {
		t.Helper()
		l.nowUs = seconds(now)
		if _, err := reader.FetchLiveSpans(context.Background(), 1, 40*time.Second, 100, FetchOpts{}); err != nil {
			t.Fatalf("FetchLiveSpans at %.0fs: %v", now, err)
		}
	}
	for now := 20.0; now <= 380; now += 30 {
		fetch(now)
		reader.CommitLiveSpans()
	}
	// The last delivered fetch reached the head at 380s. The collector then
	// fails until 560s, when the reach floor is 425s.
	fetch(560)
	if got := buf.String(); !strings.Contains(got, "from 1970-01-01T00:06:05Z to 1970-01-01T00:07:05Z") {
		t.Fatalf("warning = %q, want the range from 365s (380s less the settle) to 425s", got)
	}
}

// TestFetchLiveSpans_HealthyWalkDoesNotReadServerClock pins that the reach
// check costs a healthy walk nothing: when this host's clock puts the resume
// position well inside the window, the server's clock is not read.
func TestFetchLiveSpans_HealthyWalkDoesNotReadServerClock(t *testing.T) {
	l, reader := newLiveSpanLog(t)
	base := uint64(time.Now().Add(-30 * time.Second).UnixMicro())
	l.add(testTraceID(1), 1, base+seconds(1), 0)
	for _, now := range []uint64{base + seconds(20), base + seconds(30)} {
		l.nowUs = now
		if _, err := reader.FetchLiveSpans(context.Background(), 1, 40*time.Second, 100, FetchOpts{}); err != nil {
			t.Fatalf("FetchLiveSpans: %v", err)
		}
		reader.CommitLiveSpans()
	}
	if l.serverTimeReads != 0 {
		t.Errorf("server clock reads = %d, want 0 for a walk inside its reach", l.serverTimeReads)
	}
}

// TestFetchLiveSpans_DropsAStalledPageAfterTheRetryReach pins that the retry
// reach also bounds a page drained across fetches. Two traces whose spans
// outnumber the cap are delivered in part; when the rest can never export, the
// walk gives the page up once no delivered fetch has read from it for the
// reach, names the page's traces in one warning, and moves on to newer traces,
// rather than retry the page until the day floor drops it.
func TestFetchLiveSpans_DropsAStalledPageAfterTheRetryReach(t *testing.T) {
	const lookback = 40 * time.Second // reach: 3 x 40s + the 15s settle = 135s
	buf := captureWarns(t)
	l, reader := newLiveSpanLog(t)
	early, first, second, newer := testTraceID(4), testTraceID(1), testTraceID(2), testTraceID(3)
	// An earlier trace is delivered first, so the walk has a watermark at 1s
	// when the page is selected; the warning must still start at the page.
	l.add(early, 1, seconds(1), 0)
	for span := uint64(1); span <= 3; span++ {
		l.add(first, span, seconds(5)+span, seconds(21))
		l.add(second, span, seconds(6)+span, seconds(21))
	}
	l.add(newer, 1, seconds(150), 0)
	fetch := func(now float64) []spanIdentity {
		t.Helper()
		l.nowUs = seconds(now)
		spans, err := reader.FetchLiveSpans(context.Background(), 1, lookback, 2, FetchOpts{})
		if err != nil {
			t.Fatalf("FetchLiveSpans at %.0fs: %v", now, err)
		}
		return identities(spans)
	}

	if got := fetch(20); !equalIdentities(got, []spanIdentity{{early, 1}}) {
		t.Fatalf("fetch at 20s = %v, want the early trace", got)
	}
	reader.CommitLiveSpans()
	if got := fetch(25); !equalIdentities(got, []spanIdentity{{first, 1}, {first, 2}}) {
		t.Fatalf("fetch at 25s = %v, want two spans of the first trace", got)
	}
	reader.CommitLiveSpans() // the page is partly delivered at 25s

	// Every export fails from here on: no fetch commits.
	if got := fetch(155); !equalIdentities(got, []spanIdentity{{first, 3}, {second, 1}}) {
		t.Fatalf("fetch at 155s (130s without progress) = %v, want the page retried", got)
	}
	if strings.Contains(buf.String(), "remaining spans") {
		t.Fatalf("a page inside the reach was dropped:\n%s", buf)
	}
	buf.Reset()

	got := fetch(170) // 145s without a delivered fetch reading the page
	if !equalIdentities(got, []spanIdentity{{newer, 1}}) {
		t.Fatalf("fetch at 170s = %v, want the stalled page dropped and the newer trace read", got)
	}
	if warn := buf.String(); !strings.Contains(warn, "the remaining spans of traces whose qualifying spans finished from 1970-01-01T00:00:05Z to 1970-01-01T00:00:06Z were not exported") {
		t.Fatalf("drop warning = %q, want the page's 5s-6s range", warn)
	}
	buf.Reset()

	fetch(170) // still uncommitted: the committed walk still holds the page
	if strings.Contains(buf.String(), "remaining spans") {
		t.Fatalf("the dropped page was reported twice:\n%s", buf)
	}
}

// TestFetchLiveSpans_ReadsALargePageWholeWhileItDelivers pins that a page that
// keeps delivering is read to its end however many cycles it takes: the reach
// applies to a page without progress, not to an old one. The root query span
// finishes last, so cutting the page short would lose the query text.
func TestFetchLiveSpans_ReadsALargePageWholeWhileItDelivers(t *testing.T) {
	const lookback = 40 * time.Second
	buf := captureWarns(t)
	l, reader := newLiveSpanLog(t)
	big := testTraceID(1)
	for span := uint64(1); span <= 11; span++ {
		l.add(big, span, seconds(5)+span, 0)
	}
	l.addSpan(big, 12, seconds(4), seconds(6), 0) // the root, finishing after its children

	var got []spanIdentity
	for now := 50.0; now <= 260; now += 30 {
		l.nowUs = seconds(now)
		spans, err := reader.FetchLiveSpans(context.Background(), 1, lookback, 2, FetchOpts{})
		if err != nil {
			t.Fatalf("FetchLiveSpans at %.0fs: %v", now, err)
		}
		got = append(got, identities(spans)...)
		reader.CommitLiveSpans()
	}
	if len(got) != 12 {
		t.Fatalf("delivered %d spans %v, want all 12", len(got), got)
	}
	if strings.Contains(buf.String(), "remaining spans") {
		t.Fatalf("a delivering page was dropped:\n%s", buf)
	}
}

// TestFetchLiveSpans_ResetStartsAtTheLookbackFloor pins the reset at a new
// leadership term: a walk that forgets its position reads like a new process,
// only its own lookback window, and neither resumes from the old position nor
// reports the time in between as lost.
func TestFetchLiveSpans_ResetStartsAtTheLookbackFloor(t *testing.T) {
	const lookback = 40 * time.Second
	buf := captureWarns(t)
	l, reader := newLiveSpanLog(t)
	early, skipped, recent := testTraceID(1), testTraceID(2), testTraceID(3)
	l.add(early, 1, seconds(1), 0)
	l.add(skipped, 1, seconds(100), 0)
	l.add(recent, 1, seconds(170), 0)
	fetch := func(now float64) []spanIdentity {
		t.Helper()
		l.nowUs = seconds(now)
		spans, err := reader.FetchLiveSpans(context.Background(), 1, lookback, 100, FetchOpts{})
		if err != nil {
			t.Fatalf("FetchLiveSpans at %.0fs: %v", now, err)
		}
		return identities(spans)
	}

	if got := fetch(20); !equalIdentities(got, []spanIdentity{{early, 1}}) {
		t.Fatalf("first fetch = %v, want the early trace", got)
	}
	reader.CommitLiveSpans()

	// Another leader exported the trace at 100s while this instance stood by.
	// Without the reset, the fetch at 200s would resume from 1s, re-read the
	// trace at 100s, and warn that 5s-65s was lost.
	reader.ResetLiveSpans()
	if got := fetch(200); !equalIdentities(got, []spanIdentity{{recent, 1}}) {
		t.Fatalf("fetch after a reset = %v, want only the lookback window's trace at 170s", got)
	}
	if buf.Len() != 0 {
		t.Fatalf("a reset walk reported a loss:\n%s", buf)
	}
}
