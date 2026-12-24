package analysis

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/coltconsulting/click-dog/internal/testutil"
)

func TestDocsAnalysisSchemasMatchGoContract(t *testing.T) {
	requireInternalDocs(t)

	reportSchema := readDocsSchema(t, "analysis-report-v1.schema.json")
	comparisonReportSchema := readDocsSchema(t, "analysis-report-v2.schema.json")
	findingSchema := readDocsSchema(t, "analysis-finding-v1.schema.json")
	baselineSchema := readDocsSchema(t, "analysis-baseline-v1.schema.json")
	notificationSchema := readDocsSchema(t, "analysis-notification-v1.schema.json")

	requireSchemaConst(t, reportSchema, "schema_version", ReportSchemaVersion)
	requireRequiredFields(t, "report", reportSchema, requiredJSONFields(reflect.TypeOf(AnalysisReport{})))
	requireRequiredFields(t, "report.config", schemaDef(t, reportSchema, "config"), requiredJSONFields(reflect.TypeOf(ReportConfig{})))
	requireRequiredFields(t, "report.coverage", schemaDef(t, reportSchema, "coverage"), requiredJSONFields(reflect.TypeOf(CoverageSummary{})))
	requireRequiredFields(t, "report.analyzer_run", schemaDef(t, reportSchema, "analyzer_run"), requiredJSONFields(reflect.TypeOf(AnalyzerRun{})))
	requireReportFamilySchema(t, reportSchema)
	for name, schema := range map[string]map[string]any{"report": reportSchema, "comparison report": comparisonReportSchema} {
		requireObjectKeys(t, name+" schema", objectValue(t, schema, "properties"), allJSONFields(reflect.TypeOf(AnalysisReport{})))
		ref, _ := objectValue(t, objectValue(t, objectValue(t, schema, "properties"), "families"), "items")["$ref"].(string)
		if !strings.HasSuffix(ref, "#/$defs/report_family") {
			t.Errorf("%s families items = %q, want the shared report_family definition", name, ref)
		}
	}

	requireSchemaConst(t, comparisonReportSchema, "schema_version", ComparisonReportSchemaVersion)
	v2Required := append(requiredJSONFields(reflect.TypeOf(AnalysisReport{})), "comparison")
	sort.Strings(v2Required)
	requireRequiredFields(t, "comparison report", comparisonReportSchema, v2Required)
	requireRequiredFields(t, "comparison report.comparison", schemaDef(t, comparisonReportSchema, "comparison"), requiredJSONFields(reflect.TypeOf(ComparisonSummary{})))
	requireRequiredFields(t, "comparison report.counts", schemaDef(t, comparisonReportSchema, "comparison_counts"), requiredJSONFields(reflect.TypeOf(ComparisonCounts{})))

	requireSchemaConst(t, baselineSchema, "schema_version", BaselineSchemaVersion)
	requireRequiredFields(t, "baseline", baselineSchema, requiredJSONFields(reflect.TypeOf(BaselineSnapshot{})))
	requireRequiredFields(t, "baseline.compatibility", schemaDef(t, baselineSchema, "compatibility"), requiredJSONFields(reflect.TypeOf(BaselineCompatibility{})))
	requireRequiredFields(t, "baseline.exact_group", schemaDef(t, baselineSchema, "exact_group"), requiredJSONFields(reflect.TypeOf(BaselineExactGroup{})))
	requireRequiredFields(t, "baseline.exception_count", schemaDef(t, baselineSchema, "exception_count"), requiredJSONFields(reflect.TypeOf(BaselineExceptionCount{})))

	requireSchemaConst(t, findingSchema, "schema_version", FindingSchemaVersion)
	requireRequiredFields(t, "finding", findingSchema, requiredJSONFields(reflect.TypeOf(Finding{})))
	requireStringEnum(t, findingSchema, "severity", []string{
		string(SeverityCritical),
		string(SeverityWarning),
		string(SeverityInfo),
	})

	requireSchemaConst(t, notificationSchema, "schema_version", NotificationSchemaVersion)
	requireRequiredFields(t, "notification summary", notificationSchema, requiredJSONFields(reflect.TypeOf(NotificationSummary{})))
	requireRequiredFields(t, "notification severity counts", schemaDef(t, notificationSchema, "severity_counts"), requiredJSONFields(reflect.TypeOf(SeverityCounts{})))
	requireRequiredFields(t, "notification condition", schemaDef(t, notificationSchema, "condition"), requiredJSONFields(reflect.TypeOf(NotificationCondition{})))
}

// requireReportFamilySchema pins every field of a report family, optional ones
// included, and the caps the Go code applies.
func requireReportFamilySchema(t *testing.T, schema map[string]any) {
	t.Helper()
	family := schemaDef(t, schema, "report_family")
	hits := schemaDef(t, schema, "dimension_hits")
	hit := objectValue(t, hits, "items")
	attribution := schemaDef(t, schema, "family_attribution")
	for _, tt := range []struct {
		name   string
		schema map[string]any
		typ    reflect.Type
	}{
		{"report_family", family, reflect.TypeOf(ReportFamily{})},
		{"family_attribution", attribution, reflect.TypeOf(FamilyAttributionCoverage{})},
		{"dimension_hits item", hit, reflect.TypeOf(DimensionHit{})},
	} {
		requireRequiredFields(t, tt.name, tt.schema, requiredJSONFields(tt.typ))
		properties := objectValue(t, tt.schema, "properties")
		requireObjectKeys(t, tt.name, properties, allJSONFields(tt.typ))
		requireRequiredKeys(t, tt.name, properties, allJSONFields(tt.typ))
	}

	var dimensions []string
	for _, dim := range skewDimensions {
		dimensions = append(dimensions, dim.name)
	}
	properties := objectValue(t, family, "properties")
	documented := objectValue(t, objectValue(t, properties, "dimensions"), "properties")
	requireObjectKeys(t, "report_family.dimensions", documented, dimensions)
	requireRequiredKeys(t, "report_family.dimensions", documented, dimensions)

	if got := hits["maxItems"]; got != float64(maxReportDimensionHits) {
		t.Errorf("dimension_hits maxItems = %v, want %d", got, maxReportDimensionHits)
	}
	if got := objectValue(t, properties, "top_tables")["maxItems"]; got != float64(maxReportFamilyTables) {
		t.Errorf("top_tables maxItems = %v, want %d", got, maxReportFamilyTables)
	}
}

// requireFamilyExamples checks the families of an example report, which must
// use redaction labels rather than values that look real.
func requireFamilyExamples(t *testing.T, raw map[string]any) {
	t.Helper()
	families := arrayValue(t, raw, "families")
	coverage := objectValue(t, raw, "coverage")
	if got := coverage["query_family_count"]; got != float64(len(families)) {
		t.Errorf("example lists %d families but query_family_count is %v", len(families), got)
	}
	hits := 0
	for i, item := range families {
		family, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("families[%d] is %T, want object", i, item)
		}
		requireObjectKeys(t, "family example", family, allJSONFields(reflect.TypeOf(ReportFamily{})))
		requireRequiredKeys(t, "family example", family, requiredJSONFields(reflect.TypeOf(ReportFamily{})))
		dimensions, _ := family["dimensions"].(map[string]any)
		for name := range dimensions {
			for _, value := range arrayValue(t, dimensions, name) {
				hits++
				hit, _ := value.(map[string]any)
				if label, _ := hit["value"].(string); !strings.HasPrefix(label, name+"_") {
					t.Errorf("families[%d] %s value %q is not a redaction label", i, name, label)
				}
			}
		}
	}
	if hits == 0 {
		t.Error("example shows no redacted dimension value")
	}
}

func TestDocsAnalysisNotificationExampleMatchesGoContract(t *testing.T) {
	requireInternalDocs(t)

	data, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "examples", "analysis-notification-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode notification example: %v", err)
	}
	requireObjectKeys(t, "notification example", raw, allJSONFields(reflect.TypeOf(NotificationSummary{})))
	requireRequiredKeys(t, "notification example", raw, requiredJSONFields(reflect.TypeOf(NotificationSummary{})))
	requireObjectKeys(t, "notification total counts", objectValue(t, raw, "total_finding_counts"), allJSONFields(reflect.TypeOf(SeverityCounts{})))
	for i, item := range arrayValue(t, raw, "conditions") {
		condition, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("condition[%d] is %T, want object", i, item)
		}
		requireObjectKeys(t, "notification condition", condition, allJSONFields(reflect.TypeOf(NotificationCondition{})))
		requireRequiredKeys(t, "notification condition", condition, requiredJSONFields(reflect.TypeOf(NotificationCondition{})))
	}
	var summary NotificationSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.SchemaVersion != NotificationSchemaVersion || len(summary.Conditions) == 0 {
		t.Fatalf("notification example = %+v", summary)
	}
}

func TestDocsAnalysisReportExampleMatchesGoContract(t *testing.T) {
	requireInternalDocs(t)

	data, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "examples", "analysis-report-redacted.json"))
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode example as object: %v", err)
	}
	requireObjectKeys(t, "report example", raw, allJSONFields(reflect.TypeOf(AnalysisReport{})))
	requireRequiredKeys(t, "report example", raw, requiredJSONFields(reflect.TypeOf(AnalysisReport{})))

	requireObjectKeys(t, "report example config", objectValue(t, raw, "config"), allJSONFields(reflect.TypeOf(ReportConfig{})))
	requireRequiredKeys(t, "report example config", objectValue(t, raw, "config"), requiredJSONFields(reflect.TypeOf(ReportConfig{})))
	requireObjectKeys(t, "report example coverage", objectValue(t, raw, "coverage"), allJSONFields(reflect.TypeOf(CoverageSummary{})))
	requireRequiredKeys(t, "report example coverage", objectValue(t, raw, "coverage"), requiredJSONFields(reflect.TypeOf(CoverageSummary{})))

	requireFamilyExamples(t, raw)

	for i, item := range arrayValue(t, raw, "findings") {
		finding, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("finding[%d] is %T, want object", i, item)
		}
		requireObjectKeys(t, "finding example", finding, allJSONFields(reflect.TypeOf(Finding{})))
		requireRequiredKeys(t, "finding example", finding, requiredJSONFields(reflect.TypeOf(Finding{})))
	}
	for i, item := range arrayValue(t, raw, "analyzer_runs") {
		run, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("analyzer_runs[%d] is %T, want object", i, item)
		}
		requireObjectKeys(t, "analyzer_run example", run, allJSONFields(reflect.TypeOf(AnalyzerRun{})))
		requireRequiredKeys(t, "analyzer_run example", run, requiredJSONFields(reflect.TypeOf(AnalyzerRun{})))
	}

	var report AnalysisReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode example as AnalysisReport: %v", err)
	}
	if report.SchemaVersion != ReportSchemaVersion {
		t.Fatalf("report schema_version = %q, want %q", report.SchemaVersion, ReportSchemaVersion)
	}
	for i, finding := range report.Findings {
		if finding.SchemaVersion != FindingSchemaVersion {
			t.Fatalf("finding[%d] schema_version = %q, want %q", i, finding.SchemaVersion, FindingSchemaVersion)
		}
	}
}

func TestDocsAnalysisBaselineAndComparisonExamplesMatchGoContract(t *testing.T) {
	requireInternalDocs(t)

	baselinePath := filepath.Join(repoRoot(t), "docs", "examples", "analysis-baseline.json")
	baseline, err := LoadBaseline(baselinePath)
	if err != nil {
		t.Fatalf("load baseline example: %v", err)
	}
	if baseline.SchemaVersion != BaselineSchemaVersion {
		t.Fatalf("baseline example schema_version = %q", baseline.SchemaVersion)
	}

	data, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "examples", "analysis-comparison-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode comparison example as object: %v", err)
	}
	requireObjectKeys(t, "comparison report example", raw, allJSONFields(reflect.TypeOf(AnalysisReport{})))
	requireRequiredKeys(t, "comparison report example", raw, append(requiredJSONFields(reflect.TypeOf(AnalysisReport{})), "comparison"))
	requireObjectKeys(t, "comparison summary example", objectValue(t, raw, "comparison"), allJSONFields(reflect.TypeOf(ComparisonSummary{})))
	requireRequiredKeys(t, "comparison summary example", objectValue(t, raw, "comparison"), requiredJSONFields(reflect.TypeOf(ComparisonSummary{})))
	requireFamilyExamples(t, raw)

	var report AnalysisReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode comparison example as AnalysisReport: %v", err)
	}
	if report.SchemaVersion != ComparisonReportSchemaVersion || report.Comparison == nil {
		t.Fatalf("comparison example = %+v", report)
	}
}

func readDocsSchema(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "schemas", name))
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return schema
}

func requireInternalDocs(t *testing.T) {
	t.Helper()

	docsRoot := filepath.Join(repoRoot(t), "docs")
	info, err := os.Stat(docsRoot)
	if err == nil {
		if !info.IsDir() {
			t.Fatalf("%s exists but is not a directory", docsRoot)
		}
		return
	}
	if os.IsNotExist(err) {
		public, publicErr := testutil.IsPublicSourceTree(repoRoot(t))
		if publicErr != nil {
			t.Fatalf("identify public source tree: %v", publicErr)
		}
		if !public {
			t.Fatal("docs tree is missing from the internal repository")
		}
		t.Skip("docs are internal-only (export-ignored); schema contracts are enforced in the internal repository")
	}
	t.Fatalf("stat %s: %v", docsRoot, err)
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func requiredJSONFields(typ reflect.Type) []string {
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name, opts, ok := jsonTag(field)
		if !ok || opts["omitempty"] {
			continue
		}
		fields = append(fields, name)
	}
	sort.Strings(fields)
	return fields
}

func allJSONFields(typ reflect.Type) []string {
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		name, _, ok := jsonTag(typ.Field(i))
		if ok {
			fields = append(fields, name)
		}
	}
	sort.Strings(fields)
	return fields
}

func jsonTag(field reflect.StructField) (string, map[string]bool, bool) {
	if !field.IsExported() {
		return "", nil, false
	}
	tag := field.Tag.Get("json")
	if tag == "" || tag == "-" {
		return "", nil, false
	}
	parts := strings.Split(tag, ",")
	if parts[0] == "" {
		return "", nil, false
	}
	opts := make(map[string]bool, len(parts)-1)
	for _, opt := range parts[1:] {
		opts[opt] = true
	}
	return parts[0], opts, true
}

func schemaDef(t *testing.T, schema map[string]any, name string) map[string]any {
	t.Helper()
	defs := objectValue(t, schema, "$defs")
	return objectValue(t, defs, name)
}

func requireSchemaConst(t *testing.T, schema map[string]any, propertyName, want string) {
	t.Helper()
	properties := objectValue(t, schema, "properties")
	property := objectValue(t, properties, propertyName)
	if got, _ := property["const"].(string); got != want {
		t.Fatalf("%s const = %q, want %q", propertyName, got, want)
	}
}

func requireRequiredFields(t *testing.T, label string, schema map[string]any, want []string) {
	t.Helper()
	got := stringArrayValue(t, schema, "required")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s required fields = %v, want %v", label, got, want)
	}
}

func requireStringEnum(t *testing.T, schema map[string]any, propertyName string, want []string) {
	t.Helper()
	properties := objectValue(t, schema, "properties")
	property := objectValue(t, properties, propertyName)
	got := stringArrayValue(t, property, "enum")
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s enum = %v, want %v", propertyName, got, want)
	}
}

func requireObjectKeys(t *testing.T, label string, obj map[string]any, allowed []string) {
	t.Helper()
	allowedSet := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		allowedSet[key] = true
	}
	for key := range obj {
		if !allowedSet[key] {
			t.Fatalf("%s contains unexpected key %q (allowed: %v)", label, key, allowed)
		}
	}
}

func requireRequiredKeys(t *testing.T, label string, obj map[string]any, required []string) {
	t.Helper()
	for _, key := range required {
		if _, ok := obj[key]; !ok {
			t.Fatalf("%s is missing key %q", label, key)
		}
	}
}

func objectValue(t *testing.T, obj map[string]any, key string) map[string]any {
	t.Helper()
	raw, ok := obj[key]
	if !ok {
		t.Fatalf("missing object key %q", key)
	}
	value, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want object", key, raw)
	}
	return value
}

func arrayValue(t *testing.T, obj map[string]any, key string) []any {
	t.Helper()
	raw, ok := obj[key]
	if !ok {
		t.Fatalf("missing array key %q", key)
	}
	value, ok := raw.([]any)
	if !ok {
		t.Fatalf("%s is %T, want array", key, raw)
	}
	return value
}

func stringArrayValue(t *testing.T, obj map[string]any, key string) []string {
	t.Helper()
	raw := arrayValue(t, obj, key)
	values := make([]string, 0, len(raw))
	for _, item := range raw {
		value, ok := item.(string)
		if !ok {
			t.Fatalf("%s contains %T, want string", key, item)
		}
		values = append(values, value)
	}
	sort.Strings(values)
	return values
}
