package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coltconsulting/click-dog/internal/analysis"
)

// renderTraceDrilldownOutcome renders whichever outcome the build produced: a
// full report when a single query was selected, or the bounded candidate list
// when the recent search matched more than one. Both render in the requested
// format and both exit 0.
func renderTraceDrilldownOutcome(outcome traceDrilldownOutcome, format string) (string, error) {
	if outcome.CandidateList != nil {
		return renderTraceCandidateList(*outcome.CandidateList, format)
	}
	if outcome.Report != nil {
		return renderTraceDrilldownReport(*outcome.Report, format)
	}
	// Defensive: a build always populates exactly one branch.
	return "", errors.New("empty drilldown outcome")
}

func renderTraceDrilldownReport(report analysis.TraceDrilldownReport, format string) (string, error) {
	if format == "json" {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return "", err
		}
		return string(data) + "\n", nil
	}
	return renderTraceDrilldownTable(report), nil
}

// renderTraceCandidateList renders the bounded multi/zero-candidate result. The
// table view lists each candidate's identity and bounded metadata with a note
// to narrow the search; JSON carries the same fields under the candidate-list
// schema marker.
func renderTraceCandidateList(list traceCandidateList, format string) (string, error) {
	if format == "json" {
		data, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			return "", err
		}
		return string(data) + "\n", nil
	}

	var b strings.Builder
	analysis.PrintText(&b, "Trace drilldown candidates (source %s, %s..%s)\n",
		list.Source,
		list.Window.Start.UTC().Format(time.RFC3339),
		list.Window.End.UTC().Format(time.RFC3339))
	analysis.PrintText(&b, "  %s\n", list.Note)
	if len(list.Candidates) == 0 {
		b.WriteString("\nNo candidates matched.\n")
	} else {
		analysis.PrintText(&b, "\n%d candidate(s):\n", len(list.Candidates))
		for _, c := range list.Candidates {
			analysis.PrintText(&b, "  query_id=%s", c.QueryID)
			if c.QueryDurationMs > 0 {
				analysis.PrintText(&b, " duration_ms=%d", c.QueryDurationMs)
			}
			if c.ElapsedMs > 0 {
				analysis.PrintText(&b, " elapsed_ms=%d", c.ElapsedMs)
			}
			if !c.EventTime.IsZero() {
				analysis.PrintText(&b, " event_time=%s", c.EventTime.UTC().Format(time.RFC3339))
			}
			if c.NormalizedQueryHash != 0 {
				analysis.PrintText(&b, " normalized_query_hash=%d", c.NormalizedQueryHash)
			}
			if c.User != "" {
				analysis.PrintText(&b, " user=%s", c.User)
			}
			b.WriteString("\n")
			if c.NormalizedQuery != "" {
				analysis.PrintText(&b, "    %s\n", truncateOp(c.NormalizedQuery, 100))
			}
		}
	}
	if len(list.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range list.Warnings {
			analysis.PrintText(&b, "  warning: %s\n", w)
		}
	}
	return b.String(), nil
}

// renderTraceDrilldownTable renders the compact, uncolored human view: selected
// candidate identity, trace summary, query-log stats, then warnings. Output
// must stay friendly to logs and support bundles (no ANSI color).
func renderTraceDrilldownTable(report analysis.TraceDrilldownReport) string {
	var b strings.Builder

	analysis.PrintText(&b, "Trace drilldown (source %s, %s..%s)\n",
		report.Source,
		report.Window.Start.UTC().Format(time.RFC3339),
		report.Window.End.UTC().Format(time.RFC3339))

	if c := report.SelectedCandidate; c != nil {
		b.WriteString("\nSelected query:\n")
		if c.QueryID != "" {
			analysis.PrintText(&b, "  query_id: %s\n", c.QueryID)
		}
		if c.QueryKind != "" {
			analysis.PrintText(&b, "  kind: %s\n", c.QueryKind)
		}
		if !c.EventTime.IsZero() {
			analysis.PrintText(&b, "  event_time: %s\n", c.EventTime.UTC().Format(time.RFC3339))
		}
		if c.QueryDurationMs > 0 {
			analysis.PrintText(&b, "  query_duration_ms: %d\n", c.QueryDurationMs)
		}
		if c.ElapsedMs > 0 {
			analysis.PrintText(&b, "  elapsed_ms: %d\n", c.ElapsedMs)
		}
		if c.NormalizedQueryHash != 0 {
			analysis.PrintText(&b, "  normalized_query_hash: %d\n", c.NormalizedQueryHash)
		}
		if c.NormalizedQuery != "" {
			analysis.PrintText(&b, "  normalized_query: %s\n", c.NormalizedQuery)
		}
		if c.User != "" {
			analysis.PrintText(&b, "  user: %s\n", c.User)
		}
	}

	if t := report.Trace; t != nil {
		b.WriteString("\nTrace:\n")
		analysis.PrintText(&b, "  trace_ids: %s\n", strings.Join(t.TraceIDs, ", "))
		analysis.PrintText(&b, "  span_count: %d\n", t.SpanCount)
		if !t.EarliestStart.IsZero() {
			analysis.PrintText(&b, "  time_range: %s..%s\n",
				t.EarliestStart.UTC().Format(time.RFC3339),
				t.LatestFinish.UTC().Format(time.RFC3339))
		}
		if t.RootOperation != "" {
			analysis.PrintText(&b, "  root_operation: %s\n", t.RootOperation)
		}
		if len(t.SlowestSpans) > 0 {
			b.WriteString("  slowest spans:\n")
			// Server names are shown whole: the part that tells shards apart is
			// often the end.
			serverWidth := 0
			for _, s := range t.SlowestSpans {
				serverWidth = max(serverWidth, utf8.RuneCountInString(analysis.DisplayName(dashIfEmpty(s.Hostname))))
			}
			for _, s := range t.SlowestSpans {
				analysis.PrintText(&b, "    %8dms  %-28s server=%-*s span=%s parent=%s\n",
					s.DurationMs, truncateOp(analysis.DisplayName(s.OperationName), 28),
					serverWidth, dashIfEmpty(s.Hostname),
					s.SpanID, dashIfEmpty(s.ParentSpanID))
			}
		}
	} else {
		b.WriteString("\nTrace: no spans available\n")
	}

	if q := report.QueryLog; q != nil {
		b.WriteString("\nQuery log:\n")
		analysis.PrintText(&b, "  duration_ms: %d\n", q.QueryDurationMs)
		analysis.PrintText(&b, "  read_rows: %d  read_bytes: %d\n", q.ReadRows, q.ReadBytes)
		analysis.PrintText(&b, "  result_rows: %d  memory_usage: %d\n", q.ResultRows, q.MemoryUsage)
		if q.ExceptionCode != 0 {
			analysis.PrintText(&b, "  exception_code: %d\n", q.ExceptionCode)
		}
		if len(q.Tables) > 0 {
			analysis.PrintText(&b, "  tables: %s\n", strings.Join(q.Tables, ", "))
		}
		if q.User != "" {
			analysis.PrintText(&b, "  user: %s  client_name: %s\n", q.User, q.ClientName)
		}
	}

	if f := report.Family; f != nil {
		b.WriteString("\nSimilar family:\n")
		if f.FamilyID != "" {
			analysis.PrintText(&b, "  family_id: %s\n", f.FamilyID)
		}
		if len(f.MemberHashes) > 0 {
			analysis.PrintText(&b, "  member_hashes: %s\n", strings.Join(f.MemberHashes, ", "))
		}
		if f.RepresentativeQuery != "" {
			analysis.PrintText(&b, "  representative_query: %s\n", f.RepresentativeQuery)
		}
		if s := f.Stats; s != nil {
			analysis.PrintText(&b, "  executions: %d  failed: %d (%.1f%%)  p95_ms: %.0f  p99_ms: %.0f\n",
				s.ExecutionCount, s.FailedCount, s.FailureRate*100, s.P95DurationMs, s.P99DurationMs)
			analysis.PrintText(&b, "  max_memory: %d  p95_read_rows: %.0f  p95_read_bytes: %.0f\n",
				s.MaxMemoryUsage, s.P95ReadRows, s.P95ReadBytes)
		}
	}

	if len(report.Findings) > 0 {
		analysis.PrintText(&b, "\nFindings (%d):\n", len(report.Findings))
		shown := report.Findings
		if len(shown) > traceFindingsTableLimit {
			shown = shown[:traceFindingsTableLimit]
		}
		for _, f := range shown {
			analysis.PrintText(&b, "  [%s] %s: %s\n", f.Severity, f.ID, truncateOp(f.Title, 80))
		}
		if len(report.Findings) > traceFindingsTableLimit {
			analysis.PrintText(&b, "  (showing %d of %d findings; use --format json for the full report)\n",
				traceFindingsTableLimit, len(report.Findings))
		}
	}

	if len(report.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range report.Warnings {
			analysis.PrintText(&b, "  warning: %s\n", w)
		}
	}

	return b.String()
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func truncateOp(s string, max int) string {
	if len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
