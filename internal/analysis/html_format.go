package analysis

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The HTML report writes ratios as "26.8x" to match finding titles, which come
// from the analyzers and read the same in the table and JSON.

// nbsp keeps a number and its unit on one line.
const nbsp = "\u00a0"

func formatRatio(r float64) string {
	switch {
	case r <= 0:
		return "0x"
	case r < 0.01:
		return "<0.01x"
	case r < 1:
		return fmt.Sprintf("%.2fx", r)
	case r < 1000:
		return fmt.Sprintf("%.1fx", r)
	default:
		return formatCompact(r) + "x"
	}
}

// formatThreshold drops the decimal that whole-number thresholds do not need.
func formatThreshold(r float64) string {
	return strconv.FormatFloat(r, 'f', -1, 64) + "x"
}

func formatMillis(ms float64) string {
	switch {
	case ms >= 600_000:
		return fmt.Sprintf("%.0f"+nbsp+"min", ms/60_000)
	case ms >= 100_000:
		return fmt.Sprintf("%.0f"+nbsp+"s", ms/1000)
	case ms >= 999.5: // 999.6 would print as 1000 ms
		return fmt.Sprintf("%.2f"+nbsp+"s", ms/1000)
	case ms >= 0.995 || ms <= 0:
		return fmt.Sprintf("%.0f"+nbsp+"ms", ms)
	case ms >= 0.005:
		return fmt.Sprintf("%.2f"+nbsp+"ms", ms)
	default: // the ratio beside a median of 0 ms would make no sense
		return "under 0.01" + nbsp + "ms"
	}
}

func formatBytes(b float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	// 1023.5 would print as 1024 of the smaller unit.
	for b >= 1023.5 && i < len(units)-1 {
		b /= 1024
		i++
	}
	if i > 0 && b < 10 {
		return fmt.Sprintf("%.1f"+nbsp+"%s", b, units[i])
	}
	return fmt.Sprintf("%.0f"+nbsp+"%s", b, units[i])
}

// formatCompact shortens row counts: 5.2M, 220K, 12.
func formatCompact(v float64) string {
	units := []string{"", "K", "M", "B", "T", "Q"}
	i := 0
	for v >= 999.5 && i < len(units)-1 {
		v /= 1000
		i++
	}
	if i > 0 && v < 10 {
		return fmt.Sprintf("%.1f%s", v, units[i])
	}
	return fmt.Sprintf("%.0f%s", v, units[i])
}

// formatCount groups thousands: 2310 is 2,310.
func formatCount(n uint64) string {
	digits := strconv.FormatUint(n, 10)
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	return b.String()
}

// formatShare renders a 0..1 share as a percentage with at most one decimal.
func formatShare(r float64) string {
	return strconv.FormatFloat(math.Round(r*1000)/10, 'f', -1, 64) + "%"
}

// plural picks the noun for n, count included: "1 finding", "7 findings".
func plural(n int, one, many string) string {
	noun := many
	if n == 1 {
		noun = one
	}
	return formatCount(uint64(max(n, 0))) + " " + noun
}

// formatBelow formats a value next to a limit it did not reach. Rounding must
// not make the two look equal.
func formatBelow(value, limit float64, format func(float64) string) string {
	if value < limit && format(value) == format(limit) {
		return "just under " + format(limit)
	}
	return format(value)
}

// formatPeerRatio formats a ratio next to the thresholds it is judged by.
func formatPeerRatio(ratio, threshold float64) string {
	if text := formatBelow(ratio, threshold, formatRatio); text != formatRatio(ratio) {
		return text
	}
	return formatBelow(ratio, resourceHogCriticalRatio, formatRatio)
}

// compactDuration drops the zero parts of a duration: "24h0m0s" is "24h".
func compactDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// formatLookback turns the config echo ("24h0m0s") into "last 24 hours".
func formatLookback(lookback string) string {
	d, err := time.ParseDuration(lookback)
	if err != nil || d <= 0 {
		return "one window"
	}
	switch {
	case d == time.Hour:
		return "last hour"
	case d%time.Hour == 0:
		return fmt.Sprintf("last %d hours", d/time.Hour)
	case d == time.Minute:
		return "last minute"
	case d%time.Minute == 0 && d < 3*time.Hour:
		return fmt.Sprintf("last %d minutes", d/time.Minute)
	default:
		return "last " + compactDuration(d)
	}
}

func formatWindow(w AnalysisWindow) string {
	const minute = "2006-01-02 15:04"
	start, end := w.Start.UTC(), w.End.UTC()
	endLayout := minute
	if start.Format(time.DateOnly) == end.Format(time.DateOnly) {
		endLayout = "15:04"
	}
	return start.Format(minute) + " to " + end.Format(endLayout) + " UTC"
}

// truncateRunes shortens s for a table cell, marking the cut.
func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return strings.TrimRight(string(runes[:n]), " ") + "…"
}

// displayText makes text from ClickHouse safe to read. A control or
// text-direction character could reorder or hide the text beside it, so it is
// shown as its code. Line breaks and tabs stay: queries contain them.
func displayText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	for _, r := range s {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// DisplayName is displayText for a value that is one line, such as a user.
func DisplayName(s string) string {
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(displayText(s))
}

// shellWord quotes s for a POSIX shell when it needs quoting.
func shellWord(s string) string {
	plain := func(r rune) bool {
		return r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-+=:,@%", r))
	}
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !plain(r) }) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// svgNum prints a coordinate with one decimal, enough for a crisp mark and
// short enough for hundreds of them.
func svgNum(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
}

// svgPct prints a share of a chart's width, clamped to the chart.
func svgPct(share float64) string {
	return svgNum(math.Min(1, math.Max(0, share))*100) + "%"
}
