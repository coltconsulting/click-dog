package analysis

import (
	"math"
	"time"

	"github.com/coltconsulting/click-dog/internal/model"
)

const (
	// maxReportDimensionHits caps the values listed per dimension of one
	// ReportFamily.
	maxReportDimensionHits = 5

	// maxReportFamilyTables caps ReportFamily.TopTables.
	maxReportFamilyTables = 5

	// maxReportNameRunes caps the length of one dimension value or table name.
	// A client chooses its own name, and ClickHouse does not limit it.
	maxReportNameRunes = 256
)

// ReportFamily is one query family as the report lists it. It never holds raw
// query text. The rollup's TopUsers and TopClients are left out because
// dimension redaction does not change them. Dimensions holds the same
// information after redaction.
type ReportFamily struct {
	FamilyID            string                     `json:"family_id"`
	RepresentativeQuery string                     `json:"representative_query"`
	MemberHashes        []string                   `json:"member_hashes"`
	ExecutionCount      uint64                     `json:"execution_count"`
	P95DurationMs       float64                    `json:"p95_duration_ms"`
	P99DurationMs       float64                    `json:"p99_duration_ms"`
	MaxMemoryUsage      uint64                     `json:"max_memory_usage"`
	P95ReadRows         float64                    `json:"p95_read_rows"`
	P95ReadBytes        float64                    `json:"p95_read_bytes"`
	FirstSeen           time.Time                  `json:"first_seen"`
	LastSeen            time.Time                  `json:"last_seen"`
	TopTables           []string                   `json:"top_tables,omitempty"`
	Attribution         *FamilyAttributionCoverage `json:"attribution,omitempty"`
	Dimensions          map[string][]DimensionHit  `json:"dimensions,omitempty"`
	FindingIDs          []string                   `json:"finding_ids,omitempty"`
}

// buildReportFamilies returns the families the analyzers saw, busiest first,
// then by family ID. findings must already be in report order, which
// FindingIDs keeps.
func buildReportFamilies(input AnalysisInput, findings []Finding) []ReportFamily {
	if len(input.Families) == 0 {
		return nil
	}
	findingIDs := make(map[string][]string)
	for _, f := range findings {
		if f.FamilyID != "" {
			findingIDs[f.FamilyID] = append(findingIDs[f.FamilyID], f.ID)
		}
	}

	families := make([]ReportFamily, 0, len(input.Families))
	for _, rollup := range input.Families {
		family := ReportFamily{
			FamilyID:            rollup.FamilyID,
			RepresentativeQuery: rollup.RepresentativeQuery,
			MemberHashes:        hashStrings(rollup.MemberHashesSorted),
			ExecutionCount:      rollup.Stats.ExecutionCount,
			P95DurationMs:       finiteOrZero(rollup.Stats.P95DurationMs),
			P99DurationMs:       finiteOrZero(rollup.Stats.P99DurationMs),
			MaxMemoryUsage:      rollup.Stats.MaxMemoryUsage,
			P95ReadRows:         finiteOrZero(rollup.Stats.P95ReadRows),
			P95ReadBytes:        finiteOrZero(rollup.Stats.P95ReadBytes),
			FirstSeen:           rollup.Stats.FirstSeen.UTC(),
			LastSeen:            rollup.Stats.LastSeen.UTC(),
			TopTables:           firstN(rollup.Stats.TopTables, maxReportFamilyTables),
			Dimensions:          reportDimensions(input.DimensionsByFamily[rollup.FamilyID]),
			FindingIDs:          findingIDs[rollup.FamilyID],
		}
		for i, table := range family.TopTables {
			family.TopTables[i] = truncateRunes(table, maxReportNameRunes)
		}
		if family.MemberHashes == nil {
			family.MemberHashes = []string{}
		}
		if attribution, ok := input.AttributionByFamily[rollup.FamilyID]; ok {
			attribution.AppRatio = roundRatio(attribution.AppRatio)
			attribution.QueryNameRatio = roundRatio(attribution.QueryNameRatio)
			family.Attribution = &attribution
		}
		families = append(families, family)
	}
	sortReportFamilies(families)
	return families
}

// reportDimensions copies the top values of each known dimension. It copies
// rather than reslices so the report never shares memory with the input.
func reportDimensions(breakdown FamilyDimensionBreakdown) map[string][]DimensionHit {
	var dimensions map[string][]DimensionHit
	for _, dim := range skewDimensions {
		hits := firstN(breakdown.Values[dim.name], maxReportDimensionHits)
		if len(hits) == 0 {
			continue
		}
		for i := range hits {
			hits[i].Value = truncateRunes(hits[i].Value, maxReportNameRunes)
			hits[i].Ratio = roundRatio(hits[i].Ratio)
		}
		if dimensions == nil {
			dimensions = make(map[string][]DimensionHit, len(skewDimensions))
		}
		dimensions[dim.name] = hits
	}
	return dimensions
}

// rollup returns the part of the family that peer scoring reads, so a renderer
// can score report families with the resource_hog analyzer's own helper.
func (f ReportFamily) rollup() model.QueryFamilyRollup {
	return model.QueryFamilyRollup{
		FamilyID: f.FamilyID,
		Stats: model.QueryFamilyStats{
			ExecutionCount: f.ExecutionCount,
			P95DurationMs:  f.P95DurationMs,
			P99DurationMs:  f.P99DurationMs,
			MaxMemoryUsage: f.MaxMemoryUsage,
			P95ReadRows:    f.P95ReadRows,
			P95ReadBytes:   f.P95ReadBytes,
		},
	}
}

// firstN copies at most n leading values.
func firstN[T any](values []T, n int) []T {
	if len(values) > n {
		values = values[:n]
	}
	return append([]T(nil), values...)
}

// finiteOrZero keeps a non-finite aggregate from failing the whole JSON
// report: encoding/json rejects NaN and infinities.
func finiteOrZero(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}
