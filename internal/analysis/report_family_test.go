package analysis

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBuildReportFamilies_Bounds(t *testing.T) {
	report := htmlMaximalReport() // 200 families, 50 values per dimension
	if len(report.Families) != 200 {
		t.Fatalf("report has %d families, want 200", len(report.Families))
	}
	for _, family := range report.Families {
		if len(family.Dimensions) != len(skewDimensions) {
			t.Fatalf("%s has %d dimensions, want %d", family.FamilyID, len(family.Dimensions), len(skewDimensions))
		}
		for name, hits := range family.Dimensions {
			if len(hits) != maxReportDimensionHits {
				t.Errorf("%s %s has %d values, want %d", family.FamilyID, name, len(hits), maxReportDimensionHits)
			}
		}
		if len(family.TopTables) != maxReportFamilyTables {
			t.Errorf("%s has %d tables, want %d", family.FamilyID, len(family.TopTables), maxReportFamilyTables)
		}
	}

	input := htmlBaseInput()
	var tables []string
	for i := 0; i < 12; i++ {
		tables = append(tables, fmt.Sprintf("db.t%d", i))
	}
	input.Families = append(input.Families, htmlFamily(0, "SELECT ?", tables...))
	family := buildReportFamilies(input, nil)[0]
	if want := tables[:maxReportFamilyTables]; !reflect.DeepEqual(family.TopTables, want) {
		t.Errorf("tables = %v, want %v", family.TopTables, want)
	}

	var users []DimensionHit
	for i := range 12 {
		users = append(users, DimensionHit{Value: fmt.Sprintf("user%d", i), ExecutionCount: uint64(100 - i)})
	}
	dims := reportDimensions(FamilyDimensionBreakdown{Values: map[string][]DimensionHit{"user": users}})
	if want := users[:maxReportDimensionHits]; !reflect.DeepEqual(dims["user"], want) {
		t.Errorf("users = %v, want the busiest %v", dims["user"], want)
	}
}

func TestBuildReportFamilies_OrderAndFindingIDs(t *testing.T) {
	input := htmlBaseInput()
	input.Families = htmlOrdinaryFamilies(0, 3)
	for i, count := range []uint64{5, 90, 90} {
		input.Families[i].FamilyID = fmt.Sprintf("qf_%d", 9-i)
		input.Families[i].Stats.ExecutionCount = count
	}
	families := buildReportFamilies(input, []Finding{
		{ID: "b", FamilyID: "qf_9"}, {ID: "coverage"}, {ID: "a", FamilyID: "qf_9"},
	})
	var order []string
	for _, family := range families {
		order = append(order, family.FamilyID)
	}
	if want := []string{"qf_7", "qf_8", "qf_9"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
	if want := []string{"b", "a"}; !reflect.DeepEqual(families[2].FindingIDs, want) {
		t.Errorf("finding IDs = %v, want report order %v", families[2].FindingIDs, want)
	}
}

// The rollup's own user and client lists are never redacted, so they must not
// reach the report at all.
func TestBuildReportFamilies_OmitsUnredactedRollupValues(t *testing.T) {
	report := htmlReport(htmlAllAnalyzersInput())
	data, err := RenderJSON(report)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"JSON": data, "HTML": withPlainPayload(t, mustRenderHTML(t, report))} {
		if strings.Contains(text, "raw_rollup_user") || strings.Contains(text, "raw_rollup_client") {
			t.Errorf("%s holds a rollup user or client", name)
		}
	}
}

func TestBuildReportFamilies_DoesNotAliasInput(t *testing.T) {
	input := htmlAllAnalyzersInput()
	id := input.Families[0].FamilyID
	for _, family := range buildReportFamilies(input, nil) {
		if family.FamilyID == id {
			family.Dimensions["user"][0].Value = "changed"
			family.TopTables[0] = "changed"
		}
	}
	if input.DimensionsByFamily[id].Values["user"][0].Value == "changed" || input.Families[0].Stats.TopTables[0] == "changed" {
		t.Error("report families share memory with the analysis input")
	}
}

func TestBuildReportFamilies_NonFiniteAggregates(t *testing.T) {
	input := htmlBaseInput()
	input.Families = htmlOrdinaryFamilies(0, 2)
	input.Families[0].Stats.P95DurationMs = math.NaN()
	input.Families[0].Stats.P95ReadRows = math.Inf(1)
	report := AnalysisReport{Families: buildReportFamilies(input, nil)}
	if _, err := RenderJSON(report); err != nil {
		t.Errorf("RenderJSON: %v", err)
	}
	mustRenderHTML(t, report)
}

func TestBuildReportFamilies_CapsNameLength(t *testing.T) {
	input := htmlAllAnalyzersInput()
	long := strings.Repeat("x", 1<<20)
	input.Families[0].Stats.TopTables = []string{long}
	input.DimensionsByFamily[input.Families[0].FamilyID].Values["user"][0].Value = long
	for _, family := range buildReportFamilies(input, nil) {
		if family.FamilyID != input.Families[0].FamilyID {
			continue
		}
		want := long[:maxReportNameRunes] + "…"
		if family.TopTables[0] != want || family.Dimensions["user"][0].Value != want {
			t.Error("long names were not cut")
		}
	}
}

func TestBuildReportFamilies_Encoding(t *testing.T) {
	input := htmlBaseInput()
	family := htmlFamily(0, "SELECT ?")
	family.MemberHashesSorted = nil
	family.Stats.P99DurationMs = math.Inf(1)
	family.Stats.FirstSeen = family.Stats.FirstSeen.In(time.FixedZone("NZDT", 13*3600))
	input.Families = append(input.Families, family)
	data, err := RenderJSON(AnalysisReport{Families: buildReportFamilies(input, nil)})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"member_hashes": []`, `"p99_duration_ms": 0`, `"first_seen": "2026-09-12T06:40:00Z"`} {
		if !strings.Contains(data, want) {
			t.Errorf("JSON lacks %s:\n%s", want, data)
		}
	}
}
