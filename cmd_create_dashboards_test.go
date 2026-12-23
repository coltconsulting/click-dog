package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/coltconsulting/click-dog/internal/metrics"
)

// dashboardByName returns the shipped dashboard definition with the given
// --dashboard name, failing the test if it is absent.
func dashboardByName(t *testing.T, name string) dashboardDef {
	t.Helper()
	for _, d := range shippedDashboards {
		if d.name == name {
			return d
		}
	}
	t.Fatalf("no shipped dashboard named %q", name)
	return dashboardDef{}
}

func TestValidateDatadogSite(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "US1", input: "datadoghq.com", want: "datadoghq.com"},
		{name: "EU", input: "DATADOGHQ.EU", want: "datadoghq.eu"},
		{name: "regional", input: "ap2.datadoghq.com", want: "ap2.datadoghq.com"},
		{name: "custom", input: "demo.datadoghq.com", want: "demo.datadoghq.com"},
		{name: "government", input: "us2.ddog-gov.com", want: "us2.ddog-gov.com"},
		{name: "future root", input: "observability.example", want: "observability.example"},
		{name: "operator selected host", input: "attacker.example", want: "attacker.example"},
		{name: "userinfo injection", input: "datadoghq.com@attacker.example", wantErr: true},
		{name: "port", input: "datadoghq.com:443", wantErr: true},
		{name: "path", input: "datadoghq.com/api", wantErr: true},
		{name: "encoded authority", input: "datadoghq.com%40attacker.example", wantErr: true},
		{name: "newline", input: "datadoghq.com\nattacker.example", wantErr: true},
		{name: "trailing dot", input: "datadoghq.com.", wantErr: true},
		{name: "IP address", input: "127.0.0.1", wantErr: true},
		{name: "single label", input: "localhost", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateDatadogSite(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("validateDatadogSite(%q) = %q, want error", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateDatadogSite(%q): %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("validateDatadogSite(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestDatadogAPIURLUsesHostField(t *testing.T) {
	got := datadogAPIURL("future-observability.example", "api", "v1", "dashboard", "id with spaces")
	want := "https://api.future-observability.example/api/v1/dashboard/id%20with%20spaces"
	if got != want {
		t.Fatalf("datadogAPIURL() = %q, want %q", got, want)
	}
}

func TestHTTPDDClientRefusesRedirects(t *testing.T) {
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		if r.Header.Get("DD-API-KEY") != "" || r.Header.Get("DD-APPLICATION-KEY") != "" {
			t.Error("redirect target received Datadog credentials")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	client := &httpDDClient{apiKey: "api-secret", appKey: "app-secret", http: newDatadogHTTPClient()}
	_, err := client.do(http.MethodGet, source.URL, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("redirect response error = %v, want HTTP 307", err)
	}
	if targetHit {
		t.Fatal("Datadog client followed a redirect")
	}
}

// TestCreateDashboards_HealthChecklistPrerequisites is the contract test for
// issue #178: importing the Health dashboard must say how to turn on the
// metrics it reads. Without that step the dashboard stays blank.
func TestCreateDashboards_HealthChecklistPrerequisites(t *testing.T) {
	var buf bytes.Buffer
	printDashboardChecklist(dashboardByName(t, "health"), &buf)
	out := buf.String()

	for _, want := range []string{
		"metrics.otlp.enabled: true",
		"restart Click-Dog",
		"sudo -u click-dog /usr/local/bin/click-dog check --config /etc/click-dog/click-dog.yaml",
		"metrics.otlp.inherit_otel_connection",
		"metrics.otlp.collector_address",
		"Metrics Explorer",
		"https://click-dog.com/integrations/datadog/self-monitoring/",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("health post-import steps missing %q; got:\n%s", want, out)
		}
	}
}

// TestCreateDashboards_QueryChecklistMentionsTraces verifies the query
// dashboard steps cover the trace export and the service filter rather than
// the metrics listener (which it does not use).
func TestCreateDashboards_QueryChecklistMentionsTraces(t *testing.T) {
	var buf bytes.Buffer
	printDashboardChecklist(dashboardByName(t, "query"), &buf)
	out := buf.String()

	for _, want := range []string{
		"sudo -u click-dog /usr/local/bin/click-dog check --config /etc/click-dog/click-dog.yaml",
		"sudo -u click-dog /usr/local/bin/click-dog test export --config /etc/click-dog/click-dog.yaml",
		"@click_dog.test:true", "exporters.otel", "`service` filter", "click-dog-monitor",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("query post-import checklist missing %q; got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "metrics.enabled") || strings.Contains(out, ":9090") {
		t.Errorf("query checklist should not reference the metrics listener; got:\n%s", out)
	}
}

func TestCreateDashboards_ActivityChecklistMentionsEnrichment(t *testing.T) {
	var buf bytes.Buffer
	printDashboardChecklist(dashboardByName(t, "activity"), &buf)
	out := buf.String()

	for _, want := range []string{
		"click-dog check",
		"click-dog test export",
		"`service` filter",
		"If the config has `monitor.enrich_from_query_log: false`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("activity post-import checklist missing %q; got:\n%s", want, out)
		}
	}
}

// TestCreateDashboards_EveryDashboardHasChecklist requires numbered steps for
// every shipped dashboard, so a new one cannot ship without saying what to do
// when it is empty.
func TestCreateDashboards_EveryDashboardHasChecklist(t *testing.T) {
	for _, d := range shippedDashboards {
		if len(d.ifEmpty) == 0 {
			t.Errorf("shipped dashboard %q has no ifEmpty steps", d.name)
		}
		var buf bytes.Buffer
		printDashboardChecklist(d, &buf)
		for _, want := range []string{"If the dashboard is empty after a few minutes:", "1. "} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("dashboard %q steps missing %q; got:\n%s", d.name, want, buf.String())
			}
		}
	}
}

func TestEmbeddedDashboards_ValidJSON(t *testing.T) {
	for _, d := range shippedDashboards {
		t.Run(d.name, func(t *testing.T) {
			data, err := embeddedDashboards.ReadFile("dashboards/" + d.filename)
			if err != nil {
				t.Fatalf("reading embedded dashboard %s: %v", d.filename, err)
			}
			if len(data) == 0 {
				t.Fatalf("embedded dashboard %s is empty", d.filename)
			}
			var v map[string]interface{}
			if err := json.Unmarshal(data, &v); err != nil {
				t.Fatalf("%s is not valid JSON: %v", d.filename, err)
			}
			if _, ok := v["title"].(string); !ok {
				t.Errorf("%s: missing or non-string \"title\" field", d.filename)
			}
			if _, ok := v["widgets"].([]interface{}); !ok {
				t.Errorf("%s: missing or non-array \"widgets\" field", d.filename)
			}
		})
	}
}

// TestQueryDashboard_ServiceTemplateVariable is the contract test for
// issue #80. The query dashboard must drive its `service:` filter from a
// template variable so the dashboard works against any operator-chosen
// otel.service_name. It must:
//
//   - declare a `service` template variable with default `click-dog-monitor`
//     (the canonical default also used by `click-dog init` and config
//     defaults), and
//   - never reintroduce a hard-coded `service:<name>` literal inside a widget
//     query — only `$service` is allowed.
//
// The previous failure mode was widget queries containing
// `service:clickhouse-monitor` while `click-dog init` and config defaults
// produced `clickhouse-query-monitor`, so an out-of-the-box dashboard
// import showed no data.
func TestQueryDashboard_ServiceTemplateVariable(t *testing.T) {
	dash := loadQueryDashboard(t)

	tvs, ok := dash["template_variables"].([]interface{})
	if !ok {
		t.Fatal("template_variables missing or wrong type")
	}
	var found map[string]interface{}
	for _, tv := range tvs {
		obj, ok := tv.(map[string]interface{})
		if !ok {
			continue
		}
		if obj["name"] == "service" {
			found = obj
			break
		}
	}
	if found == nil {
		t.Fatal("query dashboard missing a `service` template variable")
	}
	if got := found["prefix"]; got != "service" {
		t.Errorf("service template variable prefix = %v, want %q", got, "service")
	}
	if got := found["default"]; got != "click-dog-monitor" {
		t.Errorf("service template variable default = %v, want %q (canonical default; matches click-dog init and config defaults)", got, "click-dog-monitor")
	}

	// `service:<word>` literal must not appear inside any widget query —
	// only the template-variable form `$service` is allowed. Allow `service`
	// to appear in note widget content (which is documentation), so we only
	// scan span search query strings.
	literalRE := regexp.MustCompile(`\bservice:[A-Za-z0-9._\-*]`)
	for _, q := range queryDashboardSpanSearchQueries(t, dash) {
		if literalRE.MatchString(q) {
			t.Errorf("widget query contains hard-coded service filter %q; use $service template variable instead", q)
		}
		if !strings.Contains(q, "$service") {
			t.Errorf("widget query missing $service template variable: %q", q)
		}
	}
}

func TestQueryDashboard_LiveSpanOnlyContract(t *testing.T) {
	dash := loadQueryDashboard(t)

	description, ok := dash["description"].(string)
	if !ok {
		t.Fatal("query dashboard missing string description")
	}
	if want := "only the queries Click-Dog sent to Datadog"; !strings.Contains(description, want) {
		t.Errorf("query dashboard description missing %q", want)
	}

	help := queryDashboardNoteContent(t, dash, "**Backfill:**")
	if want := "are not shown here"; !strings.Contains(help, want) {
		t.Errorf("query dashboard help missing %q; it must say backfill spans are absent", want)
	}

	for _, q := range queryDashboardSpanSearchQueries(t, dash) {
		if !strings.Contains(q, "resource_name:query") {
			t.Errorf("query dashboard widget query missing live resource filter: %q", q)
		}
		if !strings.Contains(q, "@click_dog.source:span_log") {
			t.Errorf("query dashboard widget query missing live source filter: %q", q)
		}
		for _, disallowed := range []string{
			"resource_name:clickhouse.query",
			"@click_dog.source:query_log",
			"@db.",
		} {
			if strings.Contains(q, disallowed) {
				t.Errorf("query dashboard widget query uses backfill-only filter/facet %q: %q", disallowed, q)
			}
		}
	}

	tvs, ok := dash["template_variables"].([]interface{})
	if !ok {
		t.Fatal("template_variables missing or wrong type")
	}
	for _, tv := range tvs {
		obj, ok := tv.(map[string]interface{})
		if !ok {
			continue
		}
		prefix, _ := obj["prefix"].(string)
		if strings.HasPrefix(prefix, "@db.") || prefix == "@click_dog.source" {
			t.Errorf("query dashboard template variable %q uses backfill/source-aware prefix %q; this dashboard is live-span-only", obj["name"], prefix)
		}
	}
}

// A chart may leave out the filter for the field it groups by, so that it still
// compares every user, client, host, or app. It must apply every other filter:
// one it ignores makes the chart show queries the reader filtered out.
func TestQueryDashboard_ChartsApplyEveryOtherFilter(t *testing.T) {
	dash := loadQueryDashboard(t)
	tvs, ok := dash["template_variables"].([]interface{})
	if !ok {
		t.Fatal("template_variables missing or wrong type")
	}

	charts := 0
	walkDashboardWidgets(t, dash, func(_, def map[string]interface{}) {
		if _, ok := def["requests"]; !ok {
			return
		}
		charts++
		facets := widgetGroupByFacets(t, def)
		searches := widgetSearchQueries(t, def)
		if len(searches) == 0 {
			t.Errorf("%q has no span search query", def["title"])
		}
		for _, search := range searches {
			terms := strings.Fields(search)
			for _, tv := range tvs {
				obj := tv.(map[string]interface{})
				name, prefix := obj["name"].(string), obj["prefix"].(string)
				if !slices.Contains(facets, prefix) && !slices.Contains(terms, "$"+name) {
					t.Errorf("%q ignores the %s filter: %q", def["title"], name, search)
				}
			}
		}
	})
	if charts == 0 {
		t.Fatal("no charts found in query dashboard")
	}
}

// Dashboard tiles use the site's status colors: green for OK,
// orange for a warning, red for a fault. Gray stays Datadog's own palette
// for idle.
const (
	healthOK   = "#2fae8f"
	healthWarn = "#f0a020"
	healthBad  = "#ef5a5a"
)

// TestDashboards_TileColorsUseStatusColors keeps every conditional format to
// the three status colors and gray, so a new tile cannot drift from the site's
// palette.
func TestDashboards_TileColorsUseStatusColors(t *testing.T) {
	for _, d := range shippedDashboards {
		t.Run(d.name, func(t *testing.T) {
			raw, err := embeddedDashboards.ReadFile("dashboards/" + d.filename)
			if err != nil {
				t.Fatalf("reading dashboard: %v", err)
			}
			assertTileColors(t, string(raw))
		})
	}
}

func assertTileColors(t *testing.T, raw string) {
	t.Helper()
	allowed := map[string]bool{healthOK: true, healthWarn: true, healthBad: true}
	formatRE := regexp.MustCompile(`"palette": "([a-z_]+)"(?:, "custom_bg_color": "(#[0-9a-f]{6})")?`)
	for _, m := range formatRE.FindAllStringSubmatch(raw, -1) {
		palette, color := m[1], m[2]
		switch {
		case palette == "custom_bg" && allowed[color]:
		case palette == "white_on_gray":
		case !strings.HasPrefix(palette, "white_on_") && palette != "custom_bg":
			// Timeseries palettes (blue, warm, grey, cool) are checked by eye.
		default:
			t.Errorf("tile format uses palette %q color %q; want custom_bg with %s, %s or %s, or white_on_gray", palette, color, healthOK, healthWarn, healthBad)
		}
	}
}

func TestHealthDashboard_CircuitBreakerSeverityOrder(t *testing.T) {
	data, err := embeddedDashboards.ReadFile("dashboards/datadog-clickdog-health.json")
	if err != nil {
		t.Fatalf("reading health dashboard: %v", err)
	}

	var dash map[string]interface{}
	if err := json.Unmarshal(data, &dash); err != nil {
		t.Fatalf("health dashboard is not valid JSON: %v", err)
	}

	cbValue := findWidgetDefinitionByTitle(t, dash, "Paused? 0 no, 1 retrying, 2 yes")
	formats := firstRequestConditionalFormats(t, cbValue)
	wantFormats := []map[string]interface{}{
		{"comparator": "=", "value": float64(0), "palette": "custom_bg", "custom_bg_color": healthOK},
		{"comparator": "=", "value": float64(1), "palette": "custom_bg", "custom_bg_color": healthWarn},
		{"comparator": "=", "value": float64(2), "palette": "custom_bg", "custom_bg_color": healthBad},
	}
	if len(formats) != len(wantFormats) {
		t.Fatalf("conditional formats length = %d, want %d", len(formats), len(wantFormats))
	}
	for i, want := range wantFormats {
		got, ok := formats[i].(map[string]interface{})
		if !ok {
			t.Fatalf("conditional format %d has type %T, want object", i, formats[i])
		}
		for key, wantValue := range want {
			if got[key] != wantValue {
				t.Errorf("conditional format %d %s = %v, want %v", i, key, got[key], wantValue)
			}
		}
	}

	cbTimeline := findWidgetDefinitionByTitle(t, dash, "Paused over time (0 no, 1 retrying, 2 yes)")
	yaxis, ok := cbTimeline["yaxis"].(map[string]interface{})
	if !ok {
		t.Fatal("circuit breaker timeline missing yaxis object")
	}
	if yaxis["min"] != "0" || yaxis["max"] != "2" {
		t.Errorf("circuit breaker timeline yaxis = %+v, want min=0 max=2", yaxis)
	}
}

// TestHealthDashboard_CockpitFleetWorstCaseAggregation is the contract test
// for issue #175. In the default one-sidecar-per-ClickHouse-node deployment the
// top cockpit must answer "is any sidecar unhealthy?" without the operator
// pre-selecting a host. Averaging across hosts lets one healthy peer mask a bad
// sidecar — and produces fractional breaker values that never match the
// 0/1/2 conditional formats — so the breaker and backoff tiles must use the
// worst-case `max` space aggregation and the last-success tile must use the
// stalest `min` timestamp from active exporters only. A per-host view grouped
// `by {host}` must surface the same signals so the offending active
// exporter is immediately identifiable without leader-gated standbys poisoning
// stale-export age.
func TestHealthDashboard_CockpitFleetWorstCaseAggregation(t *testing.T) {
	dash := loadHealthDashboard(t)

	cockpit := []struct {
		title      string
		metric     string
		wantPrefix string
	}{
		{"Paused? 0 no, 1 retrying, 2 yes", "click_dog.circuit_breaker_state", "max:"},
		{"Time since last good check", "click_dog.last_success_timestamp_seconds", "min:"},
		{"Wait between checks", "click_dog.backoff_interval_seconds", "max:"},
	}
	for _, tc := range cockpit {
		def := findWidgetDefinitionByTitle(t, dash, tc.title)
		var found bool
		for _, q := range widgetQueries(t, def) {
			query, _ := q["query"].(string)
			if !strings.Contains(query, tc.metric) {
				continue
			}
			found = true
			if !strings.HasPrefix(query, tc.wantPrefix) {
				t.Errorf("%q cockpit query %q must use %q space aggregation so one unhealthy sidecar is not hidden by healthy peers", tc.title, query, tc.wantPrefix)
			}
			if strings.HasPrefix(query, "avg:") {
				t.Errorf("%q cockpit query %q averages across the fleet, hiding a single unhealthy sidecar", tc.title, query)
			}
		}
		if !found {
			t.Errorf("%q widget has no query referencing %q", tc.title, tc.metric)
		}
	}

	perHost := findPerHostHealthWidget(t, dash)
	grouped := make(map[string]bool)
	for _, q := range widgetQueries(t, perHost) {
		query, _ := q["query"].(string)
		if !strings.Contains(query, "by {host}") {
			continue
		}
		for _, m := range []string{
			"click_dog.circuit_breaker_state",
			"click_dog.leader",
			"click_dog.last_success_timestamp_seconds",
			"click_dog.backoff_interval_seconds",
			"click_dog.topology_warning",
		} {
			if strings.Contains(query, m) {
				grouped[m] = true
			}
		}
	}
	for _, m := range []string{
		"click_dog.circuit_breaker_state",
		"click_dog.leader",
		"click_dog.last_success_timestamp_seconds",
		"click_dog.backoff_interval_seconds",
		"click_dog.topology_warning",
	} {
		if !grouped[m] {
			t.Errorf("per-host health widget missing a `by {host}` query for %q", m)
		}
	}
}

// TestHealthDashboard_StandbysDoNotLookFaulty requires role:active on every
// query of a gauge that only an exporting instance updates. An HA standby keeps
// reporting those gauges at their last value, so an unfiltered "worst of all
// hosts" tile shows a fault that ended when the instance stopped leading. The
// metric registry says which gauges those are: the ones with a role label. The
// leader and topology columns have none, so standbys still get a table row.
func TestHealthDashboard_StandbysDoNotLookFaulty(t *testing.T) {
	queried := make(map[string]bool)
	walkQueries(loadHealthDashboard(t), func(query string) {
		checkActiveRoleFilter(t, query, queried)
	})
	for _, name := range []string{
		"click_dog.circuit_breaker_state",
		"click_dog.last_success_timestamp_seconds",
		"click_dog.backoff_interval_seconds",
		"click_dog.span_log_newest_row_age_seconds",
		"click_dog.query_log_enrichment_match_ratio",
	} {
		if !queried[name] {
			t.Errorf("the dashboard has no query of %s with a role to filter on", name)
		}
	}
}

// checkActiveRoleFilter reports an error if query reads a gauge that has a role
// label without filtering on role:active, and adds each such gauge to queried.
func checkActiveRoleFilter(t *testing.T, query string, queried map[string]bool) {
	t.Helper()
	for _, m := range metricNameRE.FindAllStringSubmatch(query, -1) {
		for _, d := range metrics.CanonicalDescriptors() {
			if metrics.OTLPName(d, nil) != m[1] || !slices.Contains(d.Labels, "role") {
				continue
			}
			queried[m[1]] = true
			if !strings.Contains(query, "{role:active") {
				t.Errorf("query %q must filter on role:active", query)
			}
		}
	}
}

// TestMonitorDocs_HAStandbysDoNotAlert holds the recommended monitors to the
// rule the Health dashboard follows, and to one alert per host where a fleet-wide
// query would hide a host that stopped.
func TestMonitorDocs_HAStandbysDoNotAlert(t *testing.T) {
	if !internalTreePresent(t, "docs", "documentation") {
		return
	}
	raw, err := os.ReadFile("docs/integrations/datadog/monitors.md")
	if err != nil {
		t.Fatal(err)
	}
	docs := string(raw)

	queried := make(map[string]bool)
	for _, line := range strings.Split(docs, "\n") {
		if strings.Contains(line, ":click_dog.") {
			checkActiveRoleFilter(t, line, queried)
		}
	}
	for _, name := range []string{
		"click_dog.circuit_breaker_state",
		"click_dog.last_success_timestamp_seconds",
		"click_dog.span_log_newest_row_age_seconds",
	} {
		if !queried[name] {
			t.Errorf("no recommended monitor reads %s", name)
		}
	}

	for _, want := range []string{
		"min:click_dog.last_success_timestamp_seconds{role:active} by {host}",
		"avg:click_dog.uptime_seconds{*} by {host}",
	} {
		if !strings.Contains(docs, want) {
			t.Errorf("monitors.md does not contain %q", want)
		}
	}
}

// TestMonitorDocs_StaleExportsFormula keeps the formula to a function Datadog
// has. It rejects a monitor that calls now() as an invalid query.
func TestMonitorDocs_StaleExportsFormula(t *testing.T) {
	if !internalTreePresent(t, "docs", "documentation") {
		return
	}
	raw, err := os.ReadFile("docs/integrations/datadog/monitors.md")
	if err != nil {
		t.Fatal(err)
	}
	docs := string(raw)
	if !strings.Contains(docs, "Formula: `time() - a`") {
		t.Error("the stale-exports monitor does not use the formula `time() - a`")
	}
	if strings.Contains(docs, "now()") {
		t.Error("monitors.md uses now(), which Datadog does not have")
	}
}

// TestHealthDashboard_NotesCoverNormalEmptyAndOrangeTiles checks that the notes
// explain each tile state that looks like a fault and is not one, and a host
// that stops sending metrics, which leaves the hosts table after an hour.
func TestHealthDashboard_NotesCoverNormalEmptyAndOrangeTiles(t *testing.T) {
	notes := strings.Join(dashboardNotes(t, loadHealthDashboard(t)), "\n")
	for _, want := range []string{
		"If every tile is empty, no metrics are arriving",
		"only a standby host is selected",
		"`monitor.check_interval_s` of 60 or less",
		"**A host is missing from the table:**",
		"https://click-dog.com/integrations/datadog/monitors/",
		"`monitor.enrich_from_query_log` is `false`",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("Health dashboard notes do not contain %q", want)
		}
	}
}

// TestHealthDashboard_WithheldSpansAreCharted keeps spans withheld by the
// blacklists visible. They are also counted as filtered out, so without a line
// of their own nothing on the dashboard tells the two apart.
func TestHealthDashboard_WithheldSpansAreCharted(t *testing.T) {
	def := findWidgetDefinitionByTitle(t, loadHealthDashboard(t), "Spans per second")
	for _, q := range widgetQueries(t, def) {
		if q["query"] == "sum:click_dog.remote_work_spans_withheld{$host}.as_rate()" {
			return
		}
	}
	t.Error("Spans per second has no line for click_dog.remote_work_spans_withheld")
}

// TestQueryDashboard_PeakMemoryHasAUnit: without a unit, the table shows peak
// memory as a bare byte count.
func TestQueryDashboard_PeakMemoryHasAUnit(t *testing.T) {
	def := findWidgetDefinitionByTitle(t, loadQueryDashboard(t), "Top query families by peak memory (p95)")
	raw, err := json.Marshal(def["requests"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"unit_name":"byte"`) {
		t.Errorf("peak memory has no byte unit: %s", raw)
	}
}

// TestDashLink_UsesTheSitesAppHost covers each site in Datadog's public table.
func TestDashLink_UsesTheSitesAppHost(t *testing.T) {
	for site, want := range map[string]string{
		"datadoghq.com":     "https://app.datadoghq.com/dashboard/abc",
		"datadoghq.eu":      "https://app.datadoghq.eu/dashboard/abc",
		"ddog-gov.com":      "https://app.ddog-gov.com/dashboard/abc",
		"us3.datadoghq.com": "https://us3.datadoghq.com/dashboard/abc",
		"us5.datadoghq.com": "https://us5.datadoghq.com/dashboard/abc",
		"ap1.datadoghq.com": "https://ap1.datadoghq.com/dashboard/abc",
		"ap2.datadoghq.com": "https://ap2.datadoghq.com/dashboard/abc",
		"uk1.datadoghq.com": "https://uk1.datadoghq.com/dashboard/abc",
		"us2.ddog-gov.com":  "https://us2.ddog-gov.com/dashboard/abc",
	} {
		if got := dashLink(site, "/dashboard/abc", ""); got != want {
			t.Errorf("dashLink(%q, path) = %q, want %q", site, got, want)
		}
		if got := dashLink(site, "", "abc"); got != want {
			t.Errorf("dashLink(%q, id) = %q, want %q", site, got, want)
		}
	}
}

// TestHealthDashboard_CurrentStateIgnoresSelectedRange keeps widgets that read a
// latest value on a fixed one-hour range. Datadog averages gauges inside each
// time slot and the slots grow with the range, so on a one-week range a healthy
// server showed a two-hour-old last good check, in red. Totals and charts must
// keep following the selected range.
func TestHealthDashboard_CurrentStateIgnoresSelectedRange(t *testing.T) {
	current := 0
	walkDashboardWidgets(t, loadHealthDashboard(t), func(_, def map[string]interface{}) {
		if _, ok := def["requests"]; !ok {
			return // notes and groups have no queries
		}
		readsLatest := false
		for _, q := range widgetQueries(t, def) {
			if q["aggregator"] == "last" {
				readsLatest = true
			}
		}
		timeRange, _ := def["time"].(map[string]interface{})
		if !readsLatest {
			if timeRange != nil {
				t.Errorf("%v must follow the selected time range", def["title"])
			}
			return
		}
		current++
		if timeRange["live_span"] != "1h" {
			t.Errorf("%v shows the current state, so it needs a fixed live_span of 1h; got %v", def["title"], timeRange)
		}
	})
	if current == 0 {
		t.Fatal("no current-state widgets found")
	}
}

// TestHealthDashboard_StateChartsKeepPeaks requires rollup(max) on the pause and
// wait charts. Without it Datadog averages each bar, so a short pause shows as a
// fraction that is not on the 0/1/2 scale.
func TestHealthDashboard_StateChartsKeepPeaks(t *testing.T) {
	dash := loadHealthDashboard(t)
	for _, title := range []string{
		"Wait between checks (seconds)",
		"Paused over time (0 no, 1 retrying, 2 yes)",
	} {
		for _, q := range widgetQueries(t, findWidgetDefinitionByTitle(t, dash, title)) {
			if query, _ := q["query"].(string); !strings.HasSuffix(query, ".rollup(max)") {
				t.Errorf("%q query %q must end with .rollup(max)", title, query)
			}
		}
	}
}

func findPerHostHealthWidget(t *testing.T, dash map[string]interface{}) map[string]interface{} {
	t.Helper()
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	for _, w := range widgets {
		obj, ok := w.(map[string]interface{})
		if !ok {
			continue
		}
		def, ok := obj["definition"].(map[string]interface{})
		if !ok {
			continue
		}
		switch def["type"] {
		case "query_table", "toplist":
		default:
			continue
		}
		for _, q := range widgetQueries(t, def) {
			if s, _ := q["query"].(string); strings.Contains(s, "by {host}") {
				return def
			}
		}
	}
	t.Fatal("no per-host health widget (query_table/toplist grouped `by {host}`) found")
	return nil
}

func TestHealthDashboard_ActionStateCockpitFirstRow(t *testing.T) {
	dash := loadHealthDashboard(t)

	cockpitTitles := map[string]bool{
		"Time since last good check":      true,
		"Paused? 0 no, 1 retrying, 2 yes": true,
		"Failed checks":                   true,
		"Spans sent":                      true,
		"Wait between checks":             true,
	}
	cockpitY := make(map[string]float64, len(cockpitTitles))
	var minDataY float64
	var haveDataWidget bool

	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	for i, widget := range widgets {
		widgetObj, ok := widget.(map[string]interface{})
		if !ok {
			t.Errorf("widget %d has type %T, want object", i, widget)
			continue
		}
		def, ok := widgetObj["definition"].(map[string]interface{})
		if !ok {
			t.Errorf("widget %d definition has type %T, want object", i, widgetObj["definition"])
			continue
		}
		title, _ := def["title"].(string)
		widgetType, _ := def["type"].(string)

		layout, ok := widgetObj["layout"].(map[string]interface{})
		if !ok {
			t.Errorf("widget %q missing layout", title)
			continue
		}
		y, ok := layout["y"].(float64)
		if !ok {
			t.Errorf("widget %q layout y has type %T, want number", title, layout["y"])
			continue
		}
		if widgetType != "note" && (!haveDataWidget || y < minDataY) {
			minDataY = y
			haveDataWidget = true
		}

		if cockpitTitles[title] {
			cockpitY[title] = y
		}
	}

	for title := range cockpitTitles {
		if _, found := cockpitY[title]; !found {
			t.Errorf("top cockpit row missing %q", title)
		}
	}
	if len(cockpitY) == len(cockpitTitles) {
		cockpitRows := make(map[float64][]string)
		var minCockpitY float64
		var haveCockpitWidget bool
		for title, y := range cockpitY {
			cockpitRows[y] = append(cockpitRows[y], title)
			if !haveCockpitWidget || y < minCockpitY {
				minCockpitY = y
			}
			haveCockpitWidget = true
		}
		if len(cockpitRows) != 1 {
			t.Errorf("action-state widgets should share one cockpit row, got rows %v", cockpitRows)
		}
		if haveDataWidget && minCockpitY != minDataY {
			t.Errorf("cockpit row y=%v is not the topmost data row y=%v", minCockpitY, minDataY)
		}

	}

	for _, tc := range []struct {
		title string
		want  string
	}{
		{"Failed checks", "sum:click_dog.cycle_results{result:error,$host}.as_count()"},
		{"Spans sent", "sum:click_dog.spans_exported{$host}.as_count()"},
	} {
		def := findWidgetDefinitionByTitle(t, dash, tc.title)
		var found bool
		for _, query := range widgetQueries(t, def) {
			if query["query"] == tc.want {
				found = true
			}
		}
		if !found {
			t.Errorf("%q missing count query %q", tc.title, tc.want)
		}
	}
}

func TestHealthDashboard_ActionStateConditionalFormats(t *testing.T) {
	dash := loadHealthDashboard(t)

	tests := []struct {
		title string
		want  []map[string]interface{}
	}{
		{
			title: "Spans sent",
			want: []map[string]interface{}{
				{"comparator": ">", "value": float64(0), "palette": "custom_bg", "custom_bg_color": healthOK},
				{"comparator": "<=", "value": float64(0), "palette": "white_on_gray"},
			},
		},
		{
			title: "Failed checks",
			want: []map[string]interface{}{
				{"comparator": "<=", "value": float64(0), "palette": "custom_bg", "custom_bg_color": healthOK},
				{"comparator": ">", "value": float64(0), "palette": "custom_bg", "custom_bg_color": healthWarn},
			},
		},
		{
			title: "Wait between checks",
			want: []map[string]interface{}{
				{"comparator": ">=", "value": float64(300), "palette": "custom_bg", "custom_bg_color": healthBad},
				{"comparator": ">", "value": float64(60), "palette": "custom_bg", "custom_bg_color": healthWarn},
				{"comparator": "<=", "value": float64(60), "palette": "custom_bg", "custom_bg_color": healthOK},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.title, func(t *testing.T) {
			def := findWidgetDefinitionByTitle(t, dash, tc.title)
			formats := firstRequestConditionalFormats(t, def)
			if len(formats) != len(tc.want) {
				t.Fatalf("conditional formats length = %d, want %d", len(formats), len(tc.want))
			}
			for i, want := range tc.want {
				got, ok := formats[i].(map[string]interface{})
				if !ok {
					t.Fatalf("conditional format %d has type %T, want object", i, formats[i])
				}
				for key, wantValue := range want {
					if got[key] != wantValue {
						t.Errorf("conditional format %d %s = %v, want %v", i, key, got[key], wantValue)
					}
				}
			}
		})
	}
}

func TestHealthDashboard_BackoffConditionalFormatsFirstMatch(t *testing.T) {
	dash := loadHealthDashboard(t)
	def := findWidgetDefinitionByTitle(t, dash, "Wait between checks")
	formats := firstRequestConditionalFormats(t, def)

	tests := []struct {
		value float64
		want  string
	}{
		{value: 30, want: healthOK},
		{value: 60, want: healthOK},
		{value: 61, want: healthWarn},
		{value: 120, want: healthWarn},
		{value: 300, want: healthBad},
		{value: 600, want: healthBad},
	}
	for _, tc := range tests {
		if got := firstMatchingPalette(t, formats, tc.value); got != tc.want {
			t.Errorf("first matching backoff palette for value %v = %q, want %q", tc.value, got, tc.want)
		}
	}
}

// TestHealthDashboard_QuietServerIsNotAFault keeps normal values from being
// colored as faults. The newest-row age only covers traces slow enough to
// export, so it climbs on a quiet server. Only `query` spans carry a query ID,
// so spans_with_query_id_ratio is always low and has no tile.
func TestHealthDashboard_QuietServerIsNotAFault(t *testing.T) {
	dash := loadHealthDashboard(t)

	age := findWidgetDefinitionByTitle(t, dash, "Time since last slow query")
	var found bool
	for _, q := range widgetQueries(t, age) {
		query, _ := q["query"].(string)
		found = found || strings.Contains(query, "click_dog.span_log_newest_row_age_seconds")
	}
	if !found {
		t.Error("slow-query tile does not read click_dog.span_log_newest_row_age_seconds")
	}
	requests, ok := age["requests"].([]interface{})
	if !ok {
		t.Fatalf("slow-query tile requests has type %T, want array", age["requests"])
	}
	for i, r := range requests {
		if req, ok := r.(map[string]interface{}); ok && req["conditional_formats"] != nil {
			t.Errorf("slow-query tile request %d has conditional formats; a long gap is normal on a quiet server", i)
		}
	}
	if healthDashboardQueriedMetrics(t, dash)["click_dog.spans_with_query_id_ratio"] {
		t.Error("dashboard shows spans_with_query_id_ratio, which is low on a healthy server")
	}
}

func TestQueryDashboard_ExactFamilyWidgetsUseNormalizedFacets(t *testing.T) {
	dash := loadQueryDashboard(t)

	note := queryDashboardNoteContent(t, dash, "# Which queries are slow")
	if want := "**Query family:**"; !strings.Contains(note, want) {
		t.Errorf("top note missing %q; it must explain the term the tables use", want)
	}

	for _, title := range []string{
		"Slowest query families (p95)",
		"Top query families by rows read (p95)",
		"Top query families by peak memory (p95)",
	} {
		def := findWidgetDefinitionByTitle(t, dash, title)
		facets := widgetGroupByFacets(t, def)
		for _, want := range []string{"@query_log.normalized_query_hash", "@query_log.normalized_query"} {
			if !slices.Contains(facets, want) {
				t.Errorf("%q group_by facets = %v, missing %q", title, facets, want)
			}
		}
		if slices.Contains(facets, "resource_name") {
			t.Errorf("%q should not group exact query families by raw resource_name: %v", title, facets)
		}

		for _, query := range widgetSearchQueries(t, def) {
			if !strings.Contains(query, "@query_log.normalized_query_hash:*") {
				t.Errorf("%q search query should require normalized query hash, got %q", title, query)
			}
		}
	}
}

// TestQueryDashboard_AutomaticSectionsBeforeLogComment is the contract test
// for issue #85: the main automatic sections precede optional attribution.
// The requested layout puts exact-family p95 detail last: failure and resource
// family rankings already provide automatic value above the optional attribution
// sections. Keep that detailed appendix below both overview types, even when the
// optional sections are empty, rather than moving it back on the next reorder.
func TestQueryDashboard_AutomaticSectionsBeforeLogComment(t *testing.T) {
	dash := loadQueryDashboard(t)

	type section struct {
		title       string
		y           float64
		needsLogCmt bool
	}
	var sections []section

	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	for _, w := range widgets {
		obj, ok := w.(map[string]interface{})
		if !ok {
			continue
		}
		def, ok := obj["definition"].(map[string]interface{})
		if !ok || def["type"] != "note" {
			continue
		}
		content, ok := def["content"].(string)
		if !ok {
			continue
		}
		// Skip the top-level `# Click-Dog ...` title note (no `## `); a
		// future note with `## ` mid-prose would be picked up here too.
		if !strings.Contains(content, "## ") {
			continue
		}
		layout, ok := obj["layout"].(map[string]interface{})
		if !ok {
			t.Fatalf("section note missing layout: %v", obj["id"])
		}
		y, ok := layout["y"].(float64)
		if !ok {
			t.Fatalf("section note layout.y not numeric: %v", layout["y"])
		}
		sections = append(sections, section{
			title:       firstHeaderLine(content),
			y:           y,
			needsLogCmt: noteRequiresLogComment(content),
		})
	}

	if len(sections) == 0 {
		t.Fatal("no section-header notes found in query dashboard")
	}

	var auto, logCmt, detail []section
	for _, s := range sections {
		if s.title == "Exact Query Families" {
			detail = append(detail, s)
		} else if s.needsLogCmt {
			logCmt = append(logCmt, s)
		} else {
			auto = append(auto, s)
		}
	}
	if len(detail) != 1 {
		t.Fatalf("want one exact-family detail section, got %d", len(detail))
	}
	for _, s := range slices.Concat(auto, logCmt) {
		if s.y >= detail[0].y {
			t.Errorf("overview section %q at y=%v must precede exact-family detail at y=%v", s.title, s.y, detail[0].y)
		}
	}
	if len(auto) == 0 {
		t.Fatal("query dashboard has no automatic-value sections")
	}
	if len(logCmt) == 0 {
		t.Fatal("query dashboard has no log_comment enhancement sections")
	}

	maxAuto := auto[0].y
	maxAutoTitle := auto[0].title
	for _, s := range auto[1:] {
		if s.y > maxAuto {
			maxAuto = s.y
			maxAutoTitle = s.title
		}
	}
	minLog := logCmt[0].y
	minLogTitle := logCmt[0].title
	for _, s := range logCmt[1:] {
		if s.y < minLog {
			minLog = s.y
			minLogTitle = s.title
		}
	}
	if maxAuto >= minLog {
		t.Errorf("automatic section %q at y=%v must come before log_comment section %q at y=%v",
			maxAutoTitle, maxAuto, minLogTitle, minLog)
	}
}

func TestQueryDashboard_CockpitOnFirstScreen(t *testing.T) {
	dash := loadQueryDashboard(t)

	wantTitles := []string{
		"Queries",
		"p95 latency",
		"p99 latency",
		"Slow queries (>1s)",
	}
	// The four summary values start at y=3 and the two charts at y=5.
	const firstScreenYLimit = 6.0
	for _, title := range wantTitles {
		widget := findWidgetByTitle(t, dash, title)
		def := widget["definition"].(map[string]interface{})
		layout, ok := widget["layout"].(map[string]interface{})
		if !ok {
			t.Fatalf("%q missing layout", title)
		}
		y, ok := layout["y"].(float64)
		if !ok {
			t.Fatalf("%q layout.y not numeric: %v", title, layout["y"])
		}
		if y >= firstScreenYLimit {
			t.Errorf("cockpit widget %q at y=%v must sit on first screen (y < %v)", title, y, firstScreenYLimit)
		}
		queries := widgetSearchQueries(t, def)
		if len(queries) == 0 {
			t.Errorf("cockpit widget %q has no search queries", title)
		}
		for _, q := range queries {
			if !strings.Contains(q, "$service") {
				t.Errorf("cockpit widget %q query missing $service: %q", title, q)
			}
		}
	}
}

// TestDashboards_TopNoteSaysWhichQueriesCount covers issue #176: counts are
// only the queries Click-Dog sent, so they must not read as total ClickHouse
// traffic. The top note says it once; titles do not repeat "exported".
func TestDashboards_TopNoteSaysWhichQueriesCount(t *testing.T) {
	for name, heading := range map[string]string{
		"query":    "# Which queries are slow",
		"activity": "# Who runs which queries?",
	} {
		dash := loadEmbeddedDashboard(t, dashboardByName(t, name))
		note := queryDashboardNoteContent(t, dash, heading)
		for _, want := range []string{
			"only the queries Click-Dog sent to Datadog",
			"not all ClickHouse traffic",
			"monitor.min_trace_duration_ms",
		} {
			if !strings.Contains(note, want) {
				t.Errorf("%s top note missing %q", name, want)
			}
		}
		for _, title := range queryDashboardWidgetTitles(t, dash) {
			if strings.Contains(strings.ToLower(title), "exported") {
				t.Errorf("%s widget title %q repeats \"exported\"; the top note covers it", name, title)
			}
		}
	}
}

// TestQueryDashboard_FailuresNameTheCause keeps the error code in the failure
// table. A count of failures alone gives an operator nothing to act on.
func TestQueryDashboard_FailuresNameTheCause(t *testing.T) {
	dash := loadQueryDashboard(t)
	def := findWidgetDefinitionByTitle(t, dash, "Top failing query families")
	if facets := widgetGroupByFacets(t, def); !slices.Contains(facets, "@query_log.exception_code") {
		t.Errorf("failure table facets = %v, missing @query_log.exception_code", facets)
	}
}

// TestDashboards_CountTiles pins the count tiles on both span dashboards. They
// show 0 instead of "(No data)", and none has a color. Missing data also reads
// as 0, so green would hide an outage. A few failures are normal over a long
// time range, so red would nearly always be on.
func TestDashboards_CountTiles(t *testing.T) {
	for name, titles := range map[string][]string{
		"query":    {"Queries", "Slow queries (>1s)", "Failed queries"},
		"activity": {"Queries", "Users", "Reads", "Writes", "Schema changes (DDL)", "Failed queries"},
	} {
		dash := loadEmbeddedDashboard(t, dashboardByName(t, name))
		for _, title := range titles {
			def := findWidgetDefinitionByTitle(t, dash, title)
			req := def["requests"].([]interface{})[0].(map[string]interface{})
			formula := req["formulas"].([]interface{})[0].(map[string]interface{})["formula"]
			if formula != "default_zero(query1)" {
				t.Errorf("%s %q formula = %v, want default_zero(query1)", name, title, formula)
			}
			if got := req["conditional_formats"]; got != nil {
				t.Errorf("%s %q has conditional formats %v, want none", name, title, got)
			}
		}
	}

	note := queryDashboardNoteContent(t, loadQueryDashboard(t), "## Failures")
	if want := "can also mean missing data"; !strings.Contains(note, want) {
		t.Errorf("failures note missing %q", want)
	}
}

// TestDashboards_HelpCoversEmptyWidgets keeps the help text that explains each
// way a dashboard can be partly empty.
func TestDashboards_HelpCoversEmptyWidgets(t *testing.T) {
	for name, wants := range map[string][]string{
		"query":    {"log_comment", "monitor.enrich_from_query_log", "click-dog check", "monitor.max_query_length"},
		"activity": {"monitor.enrich_from_query_log", "click_dog.query_operation_supported", "query_kind"},
	} {
		help := queryDashboardNoteContent(t, loadEmbeddedDashboard(t, dashboardByName(t, name)), "**Backfill:**")
		for _, want := range wants {
			if !strings.Contains(help, want) {
				t.Errorf("%s help missing %q", name, want)
			}
		}
	}
}

func TestActivityDashboard_FilterAndScopeContract(t *testing.T) {
	dash := loadActivityDashboard(t)

	description, ok := dash["description"].(string)
	if !ok {
		t.Fatal("activity dashboard missing string description")
	}
	for _, want := range []string{"only the queries Click-Dog sent to Datadog", "not a complete audit log"} {
		if !strings.Contains(description, want) {
			t.Errorf("activity dashboard description missing %q", want)
		}
	}

	wantVariables := map[string]string{
		"service":     "service",
		"env":         "env",
		"user":        "@query_log.initial_user",
		"database":    "@query_log.databases",
		"table":       "@query_log.tables",
		"operation":   "@query_log.operation",
		"access_type": "@query_log.access_type",
		"host":        "@hostname",
	}
	tvs, ok := dash["template_variables"].([]interface{})
	if !ok {
		t.Fatal("activity dashboard template_variables missing or wrong type")
	}
	for _, raw := range tvs {
		tv, ok := raw.(map[string]interface{})
		if !ok {
			t.Fatalf("activity template variable has type %T, want object", raw)
		}
		name, _ := tv["name"].(string)
		prefix, _ := tv["prefix"].(string)
		want, exists := wantVariables[name]
		if !exists {
			t.Errorf("unexpected activity template variable %q", name)
			continue
		}
		if prefix != want {
			t.Errorf("activity template variable %q prefix = %q, want %q", name, prefix, want)
		}
		delete(wantVariables, name)
	}
	if len(wantVariables) > 0 {
		t.Errorf("activity dashboard missing template variables: %v", wantVariables)
	}

	queries := queryDashboardSpanSearchQueries(t, dash)
	for _, query := range queries {
		for _, want := range []string{
			"$service",
			"resource_name:query",
			"@click_dog.source:span_log",
			"@query_log.user:*",
			"$env",
			"$user",
			"$database",
			"$table",
			"$operation",
			"$access_type",
			"$host",
		} {
			if !strings.Contains(query, want) {
				t.Errorf("activity widget query missing %q: %q", want, query)
			}
		}
		for _, notWant := range []string{"@click_dog.source:query_log", "resource_name:clickhouse.query", "@db."} {
			if strings.Contains(query, notWant) {
				t.Errorf("activity widget query uses backfill-only filter %q: %q", notWant, query)
			}
		}
	}

	note := queryDashboardNoteContent(t, dash, "# Who runs which queries?")
	for _, want := range []string{"min_trace_duration_ms", "not all ClickHouse traffic", "not a complete audit record", "put stars around the name"} {
		if !strings.Contains(note, want) {
			t.Errorf("activity scope note missing %q", want)
		}
	}
}

// query_log.user names the interserver account for every shard's part of a
// distributed query, so grouping or filtering by it hides the real user. It may
// appear only as the check that a span was enriched.
func TestDashboards_UserIsWhoStartedTheQuery(t *testing.T) {
	for _, file := range []string{"dashboards/datadog-query-analysis.json", "dashboards/datadog-user-activity.json"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ReplaceAll(string(raw), "@query_log.user:*", "")
		if strings.Contains(body, "query_log.user") {
			t.Errorf("%s groups or filters by query_log.user, want query_log.initial_user", file)
		}
		if !strings.Contains(body, `"prefix": "@query_log.initial_user"`) {
			t.Errorf("%s: the user filter is not bound to query_log.initial_user", file)
		}
	}

	for name, dash := range map[string]map[string]interface{}{
		"query":    loadQueryDashboard(t),
		"activity": loadActivityDashboard(t),
	} {
		if top := dashboardNotes(t, dash)[0]; !strings.Contains(top, "can count more than once") {
			t.Errorf("%s dashboard: the top note does not say how distributed queries are counted: %q", name, top)
		}
	}

	query := loadQueryDashboard(t)
	for _, title := range []string{"Users with the most queries", "Slowest users by p95 latency"} {
		facets := widgetGroupByFacets(t, findWidgetDefinitionByTitle(t, query, title))
		if !slices.Equal(facets, []string{"@query_log.initial_user"}) {
			t.Errorf("%q groups by %v, want @query_log.initial_user", title, facets)
		}
	}
	users := widgetQueries(t, findWidgetDefinitionByTitle(t, loadActivityDashboard(t), "Users"))
	if len(users) != 1 {
		t.Fatalf("Users card has %d queries, want 1", len(users))
	}
	compute, _ := users[0]["compute"].(map[string]interface{})
	if compute["metric"] != "@query_log.initial_user" {
		t.Errorf("Users card counts %v, want @query_log.initial_user", compute["metric"])
	}
}

func TestActivityDashboard_SearchableRelationshipTables(t *testing.T) {
	dash := loadActivityDashboard(t)
	want := map[string][]string{
		"Queries by user and access type": {"@query_log.initial_user", "@query_log.access_type"},
		"Queries by user and databases":   {"@query_log.initial_user", "@query_log.databases", "@query_log.access_type"},
		"Queries by user and tables":      {"@query_log.initial_user", "@query_log.tables", "@query_log.operation"},
		"Queries by user and operation":   {"@query_log.initial_user", "@query_log.operation", "@query_log.access_type"},
	}

	for title, wantFields := range want {
		def := findWidgetDefinitionByTitle(t, dash, title)
		if got := def["type"]; got != "query_table" {
			t.Errorf("activity relationship widget %q type = %v, want query_table", title, got)
		}
		if got := def["has_search_bar"]; got != "always" {
			t.Errorf("activity relationship widget %q has_search_bar = %v, want always", title, got)
		}
		queries := widgetQueries(t, def)
		if len(queries) != 1 {
			t.Fatalf("activity relationship widget %q has %d queries, want 1", title, len(queries))
		}
		groupBy, ok := queries[0]["group_by"].(map[string]interface{})
		if !ok {
			t.Fatalf("activity relationship widget %q group_by has type %T, want flat object", title, queries[0]["group_by"])
		}
		rawFields, ok := groupBy["fields"].([]interface{})
		if !ok {
			t.Fatalf("activity relationship widget %q group_by.fields has type %T, want array", title, groupBy["fields"])
		}
		gotFields := make([]string, 0, len(rawFields))
		for _, raw := range rawFields {
			field, ok := raw.(string)
			if !ok {
				t.Fatalf("activity relationship widget %q field has type %T, want string", title, raw)
			}
			gotFields = append(gotFields, field)
		}
		if !slices.Equal(gotFields, wantFields) {
			t.Errorf("activity relationship widget %q fields = %v, want %v", title, gotFields, wantFields)
		}
	}
}

// queryDashboardWidgetTitles returns the title of every widget that has one
// (note widgets carry content, not a title, and are skipped).
func queryDashboardWidgetTitles(t *testing.T, dash map[string]interface{}) []string {
	t.Helper()
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	var out []string
	for _, widget := range widgets {
		obj, ok := widget.(map[string]interface{})
		if !ok {
			continue
		}
		def, ok := obj["definition"].(map[string]interface{})
		if !ok {
			continue
		}
		if title, ok := def["title"].(string); ok {
			out = append(out, title)
		}
	}
	return out
}

func noteRequiresLogComment(content string) bool {
	return strings.Contains(strings.ToLower(content), "@log_comment.")
}

func firstHeaderLine(content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			return strings.TrimPrefix(trimmed, "## ")
		}
	}
	return content
}

func findWidgetByTitle(t *testing.T, dash map[string]interface{}, title string) map[string]interface{} {
	t.Helper()
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	for _, widget := range widgets {
		widgetObj, ok := widget.(map[string]interface{})
		if !ok {
			t.Fatalf("widget has type %T, want object", widget)
		}
		def, ok := widgetObj["definition"].(map[string]interface{})
		if !ok {
			t.Fatalf("widget definition has type %T, want object", widgetObj["definition"])
		}
		if def["title"] == title {
			return widgetObj
		}
	}
	t.Fatalf("widget with title %q not found", title)
	return nil
}

func findWidgetDefinitionByTitle(t *testing.T, dash map[string]interface{}, title string) map[string]interface{} {
	t.Helper()
	return findWidgetByTitle(t, dash, title)["definition"].(map[string]interface{})
}

// Section headings also appear as short top-level stubs. Supply additional
// markers to select the detailed reference note; ambiguous matches fail instead
// of silently checking whichever note happens to occur first.
func queryDashboardNoteContent(t *testing.T, dash map[string]interface{}, markers ...string) string {
	t.Helper()
	if len(markers) == 0 {
		t.Fatal("note lookup requires at least one marker")
	}
	var matches []string
	for _, content := range dashboardNotes(t, dash) {
		if !slices.ContainsFunc(markers, func(marker string) bool { return !strings.Contains(content, marker) }) {
			matches = append(matches, content)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("want one note containing all markers %q, found %d", markers, len(matches))
	}
	return matches[0]
}

// Reference notes can live inside collapsible groups without dropping their
// source-contract and scrape-mapping checks.
func dashboardNotes(t *testing.T, dash map[string]interface{}) []string {
	t.Helper()
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	var notes []string
	for _, widget := range widgets {
		widgetObj, ok := widget.(map[string]interface{})
		if !ok {
			continue
		}
		def, ok := widgetObj["definition"].(map[string]interface{})
		if !ok {
			continue
		}
		if def["type"] == "group" {
			notes = append(notes, dashboardNotes(t, def)...)
			continue
		}
		if def["type"] != "note" {
			continue
		}
		content, ok := def["content"].(string)
		if !ok {
			continue
		}
		notes = append(notes, content)
	}
	return notes
}

func widgetGroupByFacets(t *testing.T, def map[string]interface{}) []string {
	t.Helper()
	var facets []string
	for _, query := range widgetQueries(t, def) {
		groupBy, _ := query["group_by"].([]interface{})
		for _, item := range groupBy {
			obj, ok := item.(map[string]interface{})
			if !ok {
				t.Fatalf("group_by item has type %T, want object", item)
			}
			if facet, ok := obj["facet"].(string); ok {
				facets = append(facets, facet)
			}
		}
	}
	return facets
}

func widgetSearchQueries(t *testing.T, def map[string]interface{}) []string {
	t.Helper()
	var out []string
	for _, query := range widgetQueries(t, def) {
		search, ok := query["search"].(map[string]interface{})
		if !ok {
			continue
		}
		if s, ok := search["query"].(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func queryDashboardSpanSearchQueries(t *testing.T, dash map[string]interface{}) []string {
	t.Helper()
	out := collectDashboardSpanSearchQueries(t, dash)
	if len(out) == 0 {
		t.Fatal("no span search queries found in query dashboard")
	}
	return out
}

func collectDashboardSpanSearchQueries(t *testing.T, dash map[string]interface{}) []string {
	t.Helper()
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	var out []string
	for i, widget := range widgets {
		widgetObj, ok := widget.(map[string]interface{})
		if !ok {
			t.Errorf("widget %d has type %T, want object", i, widget)
			continue
		}
		def, ok := widgetObj["definition"].(map[string]interface{})
		if !ok {
			t.Errorf("widget %d definition has type %T, want object", i, widgetObj["definition"])
			continue
		}
		title, _ := def["title"].(string)
		if title == "" {
			title = "<untitled>"
		}
		if def["type"] == "group" {
			out = append(out, collectDashboardSpanSearchQueries(t, def)...)
			continue
		}
		rawRequests, ok := def["requests"]
		if !ok {
			continue
		}
		requests, ok := rawRequests.([]interface{})
		if !ok {
			t.Errorf("widget %q requests has type %T, want array", title, rawRequests)
			continue
		}
		for requestIndex, request := range requests {
			requestObj, ok := request.(map[string]interface{})
			if !ok {
				t.Errorf("widget %q request %d has type %T, want object", title, requestIndex, request)
				continue
			}
			rawQueries, ok := requestObj["queries"]
			if !ok {
				continue
			}
			queries, ok := rawQueries.([]interface{})
			if !ok {
				t.Errorf("widget %q request %d queries has type %T, want array", title, requestIndex, rawQueries)
				continue
			}
			for queryIndex, query := range queries {
				queryObj, ok := query.(map[string]interface{})
				if !ok {
					t.Errorf("widget %q request %d query %d has type %T, want object", title, requestIndex, queryIndex, query)
					continue
				}
				if queryObj["data_source"] != "spans" {
					continue
				}
				search, ok := queryObj["search"].(map[string]interface{})
				if !ok {
					t.Errorf("span query in widget %q missing search object", title)
					continue
				}
				s, ok := search["query"].(string)
				if !ok {
					t.Errorf("span query in widget %q missing string search.query", title)
					continue
				}
				out = append(out, s)
			}
		}
	}
	return out
}

func widgetQueries(t *testing.T, def map[string]interface{}) []map[string]interface{} {
	t.Helper()
	requests, ok := def["requests"].([]interface{})
	if !ok {
		t.Fatalf("widget %q missing requests", def["title"])
	}
	var out []map[string]interface{}
	for _, request := range requests {
		requestObj, ok := request.(map[string]interface{})
		if !ok {
			t.Fatalf("request has type %T, want object", request)
		}
		queries, ok := requestObj["queries"].([]interface{})
		if !ok {
			continue
		}
		for _, query := range queries {
			queryObj, ok := query.(map[string]interface{})
			if !ok {
				t.Fatalf("query has type %T, want object", query)
			}
			out = append(out, queryObj)
		}
	}
	return out
}

func firstRequestConditionalFormats(t *testing.T, def map[string]interface{}) []interface{} {
	t.Helper()
	requests, ok := def["requests"].([]interface{})
	if !ok || len(requests) == 0 {
		t.Fatalf("widget %q missing requests", def["title"])
	}
	request, ok := requests[0].(map[string]interface{})
	if !ok {
		t.Fatalf("first request has type %T, want object", requests[0])
	}
	formats, ok := request["conditional_formats"].([]interface{})
	if !ok {
		t.Fatalf("widget %q missing conditional_formats", def["title"])
	}
	return formats
}

func firstMatchingPalette(t *testing.T, formats []interface{}, value float64) string {
	t.Helper()
	for i, raw := range formats {
		format, ok := raw.(map[string]interface{})
		if !ok {
			t.Fatalf("conditional format %d has type %T, want object", i, raw)
		}
		comparator, ok := format["comparator"].(string)
		if !ok {
			t.Fatalf("conditional format %d comparator has type %T, want string", i, format["comparator"])
		}
		threshold, ok := format["value"].(float64)
		if !ok {
			t.Fatalf("conditional format %d value has type %T, want number", i, format["value"])
		}
		matches, supported := conditionalFormatMatches(value, comparator, threshold)
		if !supported {
			t.Fatalf("conditional format %d uses unsupported comparator %q; update conditionalFormatMatches", i, comparator)
		}
		if matches {
			palette, ok := format["palette"].(string)
			if !ok {
				t.Fatalf("conditional format %d palette has type %T, want string", i, format["palette"])
			}
			if palette == "custom_bg" {
				color, _ := format["custom_bg_color"].(string)
				return color
			}
			return palette
		}
	}
	t.Fatalf("no conditional format matched value %v", value)
	return ""
}

func conditionalFormatMatches(value float64, comparator string, threshold float64) (bool, bool) {
	switch comparator {
	case "=":
		return value == threshold, true
	case ">":
		return value > threshold, true
	case ">=":
		return value >= threshold, true
	case "<":
		return value < threshold, true
	case "<=":
		return value <= threshold, true
	default:
		return false, false
	}
}

// healthDashboardMetric describes one click-dog Prometheus metric and the
// Datadog Agent OpenMetrics rename it should be configured with. The rename under the
// `click_dog` namespace gives the OTLP name the health dashboard widgets query;
// the scrape also adds `.count` to counters.
//
// This list is the contract: it must match (a) the metrics emitted by
// internal/metrics.Metrics.Handler, (b) the YAML rename blocks in
// dashboards/README.md and the self-monitoring docs, and (c) the metric names
// in every widget query. Each of those three is asserted by a test below.
type healthDashboardMetric struct {
	prom   string // Prometheus metric name as exposed at /metrics
	rename string // value used after the colon in the OpenMetrics `metrics:` list
}

func healthDashboardOTLPNames() map[string]bool {
	out := make(map[string]bool, len(metrics.CanonicalDescriptors()))
	for _, d := range metrics.CanonicalDescriptors() {
		out[metrics.OTLPName(d, nil)] = true
	}
	return out
}

var healthDashboardMapping = []healthDashboardMetric{
	{prom: "click_dog_spans_exported_total", rename: "spans_exported"},
	{prom: "click_dog_spans_filtered_total", rename: "spans_filtered"},
	{prom: "click_dog_remote_work_spans_withheld_total", rename: "remote_work_spans_withheld"},
	{prom: "click_dog_spans_duplicates_total", rename: "spans_duplicates"},
	{prom: "click_dog_export_attempts_total", rename: "export_attempts"},
	{prom: "click_dog_export_accepted_total", rename: "export_accepted"},
	{prom: "click_dog_export_errors_total", rename: "export_errors"},
	{prom: "click_dog_export_repaired_strings_total", rename: "export_repaired_strings"},
	{prom: "click_dog_cycle_results_total", rename: "cycle_results"},
	{prom: "click_dog_circuit_breaker_state", rename: "circuit_breaker_state"},
	{prom: "click_dog_leader", rename: "leader"},
	{prom: "click_dog_backoff_interval_seconds", rename: "backoff_interval_seconds"},
	{prom: "click_dog_last_success_timestamp_seconds", rename: "last_success_timestamp_seconds"},
	{prom: "click_dog_uptime_seconds", rename: "uptime_seconds"},
	{prom: "click_dog_last_cycle_duration_seconds", rename: "last_cycle_duration_seconds"},
	{prom: "click_dog_last_cycle_exported_spans", rename: "last_cycle_exported_spans"},
	{prom: "click_dog_last_cycle_filtered_spans", rename: "last_cycle_filtered_spans"},
	{prom: "click_dog_last_cycle_duplicate_spans", rename: "last_cycle_duplicate_spans"},
	// ClickHouse data-plane health (#183). The dashboards/README.md and
	// self-monitoring docs rename lists and this slice must stay in lockstep;
	// TestHealthDashboard_* tests pin them against each other.
	{prom: "click_dog_span_log_last_poll_timestamp_seconds", rename: "span_log_last_poll_timestamp_seconds"},
	{prom: "click_dog_span_log_newest_row_age_seconds", rename: "span_log_newest_row_age_seconds"},
	{prom: "click_dog_span_log_rows_last_cycle", rename: "span_log_rows_last_cycle"},
	{prom: "click_dog_query_log_enrichment_attempts_total", rename: "query_log_enrichment_attempts"},
	{prom: "click_dog_query_log_enrichment_successes_total", rename: "query_log_enrichment_successes"},
	{prom: "click_dog_query_log_enrichment_failures_total", rename: "query_log_enrichment_failures"},
	{prom: "click_dog_query_log_enrichment_match_ratio", rename: "query_log_enrichment_match_ratio"},
	{prom: "click_dog_spans_with_query_id_ratio", rename: "spans_with_query_id_ratio"},
	{prom: "click_dog_normalized_query_supported", rename: "normalized_query_supported"},
	{prom: "click_dog_query_operation_supported", rename: "query_operation_supported"},
	// Topology self-audit (sidecar + use_cluster_queries anti-pattern). Same
	// lockstep as above.
	{prom: "click_dog_topology_warning", rename: "topology_warning"},
}

// metricNameRE matches a Datadog metric reference inside a widget query. The
// queries look like `avg:click_dog.uptime_seconds{$host}` or
// `sum:click_dog.spans_exported{$host}.as_rate()` — the metric name is
// the dotted identifier between the aggregator colon and the `{` selector.
// TestHealthDashboard_MetricNameRegex pins the regex's behavior against
// representative samples so a silent regression here can't let
// TestHealthDashboard_QueriesMatchOTLPProfile pass with a partial
// extraction.
var metricNameRE = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_.])([a-z][a-z0-9_]*(?:\.[a-z0-9_]+)+)\{`)

// TestHealthDashboard_QueriesMatchOTLPProfile is the contract test for the
// default OTLP self-metrics path. Every metric name a health-dashboard widget
// queries must match the canonical descriptor -> OTLP profile renderer. The
// Datadog Agent's OTLP receiver stores monotonic sums as count metrics under
// the same name, with no `.count` suffix; the OpenMetrics check is the path
// that adds `.count`.
//
// Direction is one-way by design: queries ⊆ mapping. A mapping entry with no
// corresponding widget query is allowed (it represents an emitted metric
// the current dashboard layout doesn't surface yet). The reverse direction
// — every emitted metric must be in the mapping — is enforced by
// TestHealthDashboard_MappingCoversEmittedMetrics, which keeps the
// OpenMetrics mapping from silently lagging behind internal/metrics.
func TestHealthDashboard_QueriesMatchOTLPProfile(t *testing.T) {
	dash := loadHealthDashboard(t)

	expected := healthDashboardOTLPNames()

	queried := healthDashboardQueriedMetrics(t, dash)
	if len(queried) == 0 {
		t.Fatal("no metric names extracted from health dashboard queries")
	}
	for name := range queried {
		if !expected[name] {
			t.Errorf("health dashboard queries metric %q which is not produced by the default OTLP profile; "+
				"update internal/metrics descriptors/profile or the dashboard query", name)
		}
	}
}

// TestHealthDashboard_ScrapeMappingMatchesOTLPNames verifies that every
// OpenMetrics rename, under the `click_dog` namespace, gives the name the OTLP
// push sends. On the scrape the Agent also appends `.count` to counters; the
// docs tell scrape users to add `.count` to the counter queries.
func TestHealthDashboard_ScrapeMappingMatchesOTLPNames(t *testing.T) {
	otlp := healthDashboardOTLPNames()
	for _, m := range healthDashboardMapping {
		name := "click_dog." + m.rename
		if !otlp[name] {
			t.Errorf("scrape rename %q -> %q yields %q, which the OTLP push does not send", m.prom, m.rename, name)
		}
	}
}

// TestHealthDashboard_ScrapeDocsMatchMapping pins the rename lists in
// dashboards/README.md and the Datadog self-monitoring page to the mapping,
// so a copy-pasted Agent config yields the names the dashboard queries, plus
// `.count` on counters.
func TestHealthDashboard_ScrapeDocsMatchMapping(t *testing.T) {
	want := make(map[string]string, len(healthDashboardMapping))
	for _, m := range healthDashboardMapping {
		want[m.prom] = m.rename
	}
	paths := []string{"dashboards/README.md"}
	if internalTreePresent(t, "docs", "documentation") {
		paths = append(paths, "docs/integrations/datadog/self-monitoring.md")
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		got := parseRenamePairs(t, string(raw))
		if len(got) != len(want) {
			t.Errorf("%s defines %d rename pairs, mapping has %d", path, len(got), len(want))
		}
		for prom, rename := range want {
			if got[prom] != rename {
				t.Errorf("%s renames %q to %q, mapping says %q", path, prom, got[prom], rename)
			}
		}
	}
}

// TestHealthDashboard_MappingCoversEmittedMetrics verifies every metric
// emitted by internal/metrics.Metrics.Handler appears in the dashboard
// mapping. This catches the case where someone adds a new metric to
// internal/metrics without updating the README and integration docs
// together.
func TestHealthDashboard_MappingCoversEmittedMetrics(t *testing.T) {
	emitted := emittedPrometheusMetrics(t)

	mapped := make(map[string]bool, len(healthDashboardMapping))
	for _, m := range healthDashboardMapping {
		mapped[m.prom] = true
	}

	var missing []string
	for _, name := range emitted {
		if !mapped[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("metrics emitted at /metrics but not in healthDashboardMapping: %v\n"+
			"add them to dashboards/README.md, docs/integrations/datadog/self-monitoring.md, "+
			"and healthDashboardMapping", missing)
	}
}

// TestHealthDashboard_MetricNameRegex pins metricNameRE against the four
// query shapes the dashboard uses: bare scalar (`avg:foo.bar{$host}`),
// rate-wrapped (`sum:foo.bar{$host}.as_rate()`), formula reference
// (`time() - query1` — no metric expected), and aggregator-prefixed timeseries
// (`max:foo.bar{$host}`). Without this test, a regex change that silently
// stopped matching one of those shapes would let
// TestHealthDashboard_QueriesMatchOTLPProfile pass with a partial
// extraction (queries ⊆ mapping holds vacuously when fewer queries are seen).
func TestHealthDashboard_MetricNameRegex(t *testing.T) {
	cases := []struct {
		query string
		want  []string
	}{
		{"avg:click_dog.uptime_seconds{$host}", []string{"click_dog.uptime_seconds"}},
		{"sum:click_dog.spans_exported{$host}.as_rate()", []string{"click_dog.spans_exported"}},
		{"max:click_dog.circuit_breaker_state{$host}", []string{"click_dog.circuit_breaker_state"}},
		{"time() - query1", nil},
		// Tag-grouped form used by the cycle_results timeseries widget. The
		// `by {result}` clause has its own `{` but the inner identifier is a
		// single token (no dot), so the regex must NOT capture it as a
		// second metric.
		{"sum:click_dog.cycle_results{$host} by {result}.as_rate()", []string{"click_dog.cycle_results"}},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			matches := metricNameRE.FindAllStringSubmatch(tc.query, -1)
			var got []string
			for _, m := range matches {
				got = append(got, m[1])
			}
			if len(got) != len(tc.want) {
				t.Fatalf("metricNameRE captures from %q = %v, want %v", tc.query, got, tc.want)
			}
			for i, w := range tc.want {
				if got[i] != w {
					t.Errorf("metricNameRE captures[%d] from %q = %q, want %q", i, tc.query, got[i], w)
				}
			}
		})
	}
}

// TestHealthDashboard_WidgetIDsUnique guards against accidental ID
// collisions on merge. Datadog's import API silently keeps one widget
// and drops the other when two share an `id`, so a duplicate is a
// vanished tile with no error to point at. Cheap insurance for a JSON
// document that gets edited by hand.
func TestHealthDashboard_WidgetIDsUnique(t *testing.T) {
	dash := loadHealthDashboard(t)
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	seen := make(map[float64]int, len(widgets))
	for i, w := range widgets {
		obj, ok := w.(map[string]interface{})
		if !ok {
			t.Fatalf("widget %d has type %T, want object", i, w)
		}
		raw, ok := obj["id"]
		if !ok {
			t.Errorf("widget %d missing id field", i)
			continue
		}
		// JSON numbers decode to float64 through encoding/json — the IDs
		// in the dashboard JSON are integers, but the Go-level type is
		// float64. Comparing as float64 is exact for values that fit.
		id, ok := raw.(float64)
		if !ok {
			t.Errorf("widget %d id has type %T, want number", i, raw)
			continue
		}
		if first, dup := seen[id]; dup {
			t.Errorf("widget id %v duplicated at indices %d and %d", id, first, i)
		}
		seen[id] = i
	}
}

func loadHealthDashboard(t *testing.T) map[string]interface{} {
	t.Helper()
	data, err := embeddedDashboards.ReadFile("dashboards/datadog-clickdog-health.json")
	if err != nil {
		t.Fatalf("reading health dashboard: %v", err)
	}
	var dash map[string]interface{}
	if err := json.Unmarshal(data, &dash); err != nil {
		t.Fatalf("health dashboard is not valid JSON: %v", err)
	}
	return dash
}

func loadQueryDashboard(t *testing.T) map[string]interface{} {
	t.Helper()
	data, err := embeddedDashboards.ReadFile("dashboards/datadog-query-analysis.json")
	if err != nil {
		t.Fatalf("reading query dashboard: %v", err)
	}
	var dash map[string]interface{}
	if err := json.Unmarshal(data, &dash); err != nil {
		t.Fatalf("query dashboard is not valid JSON: %v", err)
	}
	return dash
}

func loadActivityDashboard(t *testing.T) map[string]interface{} {
	t.Helper()
	data, err := embeddedDashboards.ReadFile("dashboards/datadog-user-activity.json")
	if err != nil {
		t.Fatalf("reading activity dashboard: %v", err)
	}
	var dash map[string]interface{}
	if err := json.Unmarshal(data, &dash); err != nil {
		t.Fatalf("activity dashboard is not valid JSON: %v", err)
	}
	return dash
}

func healthDashboardQueriedMetrics(t *testing.T, dash map[string]interface{}) map[string]bool {
	t.Helper()
	out := make(map[string]bool)
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	for _, w := range widgets {
		walkQueries(w, func(q string) {
			for _, match := range metricNameRE.FindAllStringSubmatch(q, -1) {
				out[match[1]] = true
			}
		})
	}
	return out
}

func walkQueries(node interface{}, visit func(string)) {
	switch v := node.(type) {
	case map[string]interface{}:
		for k, val := range v {
			if k == "query" {
				if s, ok := val.(string); ok {
					visit(s)
				}
			}
			walkQueries(val, visit)
		}
	case []interface{}:
		for _, item := range v {
			walkQueries(item, visit)
		}
	}
}

// renamePairRE captures `      - click_dog_foo_total: foo.bar` lines from the
// docs' YAML. Anchored to a leading dash so prose mentions of metric names
// are not parsed as renames.
var renamePairRE = regexp.MustCompile(`(?m)^\s*-\s+(click_dog_[a-z0-9_]+)\s*:\s*([a-z][a-z0-9_.]*)\s*$`)

// parseRenamePairs extracts Prometheus → Datadog rename pairs from a YAML
// block. Duplicates fail the test: a stray copy of the same
// rename line would silently overwrite the first occurrence and lead to a
// misleading "0 rename pairs found" or wrong-value error from the calling
// test.
func parseRenamePairs(t *testing.T, yaml string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, m := range renamePairRE.FindAllStringSubmatch(yaml, -1) {
		if existing, dup := out[m[1]]; dup {
			t.Errorf("duplicate rename for %q (first %q, then %q)", m[1], existing, m[2])
		}
		out[m[1]] = m[2]
	}
	return out
}

// emittedPrometheusMetrics returns the click-dog metric names exposed by
// internal/metrics.Metrics.Handler. We exercise the real handler rather than
// duplicating the metric list in this test so adding a new metric to
// internal/metrics is enough to surface it here.
//
// We filter to the `click_dog_` prefix so the test is not sensitive to which
// Prometheus registry the handler uses. The current handler hand-writes the
// click-dog text exposition format and emits nothing else, but if a future
// refactor switched to e.g. promhttp on the default registerer this filter
// keeps the test from drowning in `go_*`, `process_*`, and
// `promhttp_metric_handler_requests_total` noise.
func emittedPrometheusMetrics(t *testing.T) []string {
	t.Helper()
	m := metrics.NewMetrics()
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}

	seen := make(map[string]bool)
	for _, line := range strings.Split(string(buf), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// `metric_name value` or `metric_name{labels} value`
		end := strings.IndexAny(line, " {")
		if end <= 0 {
			continue
		}
		name := line[:end]
		if !strings.HasPrefix(name, "click_dog_") {
			continue
		}
		seen[name] = true
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// queryDashboardWidgetByTitle returns the definition of the first widget whose
// title matches, so threshold/format assertions don't depend on widget order.
func queryDashboardWidgetByTitle(t *testing.T, dash map[string]interface{}, title string) map[string]interface{} {
	t.Helper()
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	for _, w := range widgets {
		obj, ok := w.(map[string]interface{})
		if !ok {
			continue
		}
		def, ok := obj["definition"].(map[string]interface{})
		if !ok {
			continue
		}
		if def["title"] == title {
			return def
		}
	}
	t.Fatalf("query dashboard has no widget titled %q", title)
	return nil
}

// TestQueryDashboard_WidgetIDsUnique guards against duplicate widget IDs as the
// dashboard grows — Datadog tolerates dupes on import but they make later
// programmatic edits (and overlap reasoning) ambiguous.
func TestQueryDashboard_WidgetIDsUnique(t *testing.T) {
	dash := loadQueryDashboard(t)
	widgets, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatal("dashboard widgets missing or wrong type")
	}
	seen := make(map[float64]string, len(widgets))
	for i, w := range widgets {
		obj, ok := w.(map[string]interface{})
		if !ok {
			t.Errorf("widget %d has type %T, want object", i, w)
			continue
		}
		id, ok := obj["id"].(float64)
		if !ok {
			t.Errorf("widget %d missing numeric id", i)
			continue
		}
		def, _ := obj["definition"].(map[string]interface{})
		title, _ := def["title"].(string)
		if prev, dup := seen[id]; dup {
			t.Errorf("duplicate widget id %.0f: %q and %q", id, prev, title)
		}
		seen[id] = title
	}
}

// TestQueryDashboard_LatencyTilesAndFailures locks two decisions from the
// dashboard-improvements PR:
//   - the Failures tile keys off the exception-code facet, and
//   - the latency tiles ship a sparkline but NO color thresholds. We have no
//     way to know an operator's target latency, so the tiles assert no
//     good/bad opinion by default (a documented conditional_formats block lives
//     in dashboards/README.md for operators who do have an SLO). This guards
//     against someone re-introducing arbitrary thresholds.
func TestQueryDashboard_LatencyTilesAndFailures(t *testing.T) {
	dash := loadQueryDashboard(t)

	// Failed-queries KPI filters on the exception-code facet.
	failed := queryDashboardWidgetByTitle(t, dash, "Failed queries")
	requests, _ := failed["requests"].([]interface{})
	if len(requests) == 0 {
		t.Fatal(`"Failed queries" widget has no requests`)
	}
	req0, _ := requests[0].(map[string]interface{})
	queries, _ := req0["queries"].([]interface{})
	if len(queries) == 0 {
		t.Fatal(`"Failed queries" widget request has no queries`)
	}
	q0, _ := queries[0].(map[string]interface{})
	search, _ := q0["search"].(map[string]interface{})
	if s, _ := search["query"].(string); !strings.Contains(s, "@query_log.exception_code:>0") {
		t.Errorf(`"Failed queries" must filter on @query_log.exception_code:>0; got %q`, s)
	}

	// Latency tiles: sparkline present, color thresholds absent (no SLO opinion).
	for _, title := range []string{"p95 latency", "p99 latency"} {
		def := queryDashboardWidgetByTitle(t, dash, title)
		if _, ok := def["timeseries_background"].(map[string]interface{}); !ok {
			t.Errorf("%s should keep its timeseries_background sparkline", title)
		}
		reqs, _ := def["requests"].([]interface{})
		for i, raw := range reqs {
			req, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if _, has := req["conditional_formats"]; has {
				t.Errorf("%s request %d carries conditional_formats; latency tiles ship without color thresholds (we don't know the operator's SLO) — add a documented block to README instead", title, i)
			}
		}
	}
}

// --- dashboard update flow ------------------------------------------------

// fakeDDClient records calls so reconcileDashboard can be exercised without
// touching the network.
type fakeDDClient struct {
	dashboards []ddDashboardSummary
	listErr    error
	created    [][]byte
	updated    map[string][]byte
}

func (f *fakeDDClient) list() ([]ddDashboardSummary, error) { return f.dashboards, f.listErr }
func (f *fakeDDClient) create(body []byte) (string, error) {
	f.created = append(f.created, body)
	return "/dashboard/new-id", nil
}
func (f *fakeDDClient) update(id string, body []byte) (string, error) {
	if f.updated == nil {
		f.updated = map[string][]byte{}
	}
	f.updated[id] = body
	return "/dashboard/" + id, nil
}

// queryDashFingerprint returns the embedded query dashboard's content hash and
// title — the two values reconcileDashboard keys on.
func queryDashFingerprint(t *testing.T) (hash, title string) {
	t.Helper()
	raw, err := embeddedDashboards.ReadFile("dashboards/datadog-query-analysis.json")
	if err != nil {
		t.Fatalf("reading embedded query dashboard: %v", err)
	}
	var d map[string]interface{}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parsing embedded query dashboard: %v", err)
	}
	return sha256Hex(raw), d["title"].(string)
}

// markerString builds a dashboard description carrying a marker, using the real
// stampDashboardMarker so the fixture can't drift from the production format.
func markerString(name, ver, hash string) string {
	d := map[string]interface{}{"description": "Some prose."}
	stampDashboardMarker(d, name, ver, hash)
	return d["description"].(string)
}

func TestDashboardMarker_RoundTrip(t *testing.T) {
	dash := map[string]interface{}{"description": "Original prose."}
	stampDashboardMarker(dash, "query", "v26.06.3-beta", "abc123")
	desc := dash["description"].(string)
	if !strings.Contains(desc, "Original prose.") {
		t.Errorf("stamp dropped existing prose: %q", desc)
	}
	mk, ok := parseDashboardMarker(desc)
	if !ok {
		t.Fatalf("marker not parseable after stamp: %q", desc)
	}
	if mk.name != "query" || mk.version != "v26.06.3-beta" || mk.hash != "abc123" {
		t.Errorf("round-trip mismatch: %+v", mk)
	}

	// Re-stamping replaces, never duplicates.
	stampDashboardMarker(dash, "query", "v99", "def456")
	desc = dash["description"].(string)
	if got := strings.Count(desc, "<!-- clickdog:"); got != 1 {
		t.Errorf("expected exactly one marker after re-stamp, got %d in %q", got, desc)
	}
	mk, _ = parseDashboardMarker(desc)
	if mk.hash != "def456" {
		t.Errorf("re-stamp hash = %q, want def456", mk.hash)
	}

	if _, ok := parseDashboardMarker("no marker here"); ok {
		t.Error("parseDashboardMarker reported a marker where there is none")
	}
}

func TestResolveOnExists_FlagAndHeadless(t *testing.T) {
	var out bytes.Buffer
	// Explicit --on-exists wins, even on a terminal.
	for _, want := range []string{"skip", "overwrite", "new"} {
		got := resolveOnExists(reconcileOpts{onExists: want, interactive: true}, dashboardByName(t, "query"), &out)
		if got != want {
			t.Errorf("onExists=%q resolved to %q", want, got)
		}
	}
	// No flag + not a terminal → skip (never block or surprise-overwrite).
	if got := resolveOnExists(reconcileOpts{onExists: "", interactive: false}, dashboardByName(t, "query"), &out); got != "skip" {
		t.Errorf("headless default = %q, want skip", got)
	}
}

func TestPromptOnExists(t *testing.T) {
	cases := map[string]string{
		"o\n":         "overwrite",
		"overwrite\n": "overwrite",
		"n\n":         "new",
		"s\n":         "skip",
		"\n":          "skip", // bare Enter takes the [s] default
		"":            "skip", // EOF
		"huh?\nn\n":   "new",  // re-prompt past garbage
	}
	for input, want := range cases {
		var out bytes.Buffer
		got := promptOnExists(strings.NewReader(input), &out, dashboardByName(t, "query"))
		if got != want {
			t.Errorf("input %q -> %q, want %q", input, got, want)
		}
	}
}

// TestPromptOnExists_OverlongLineSkips pins the bounded read: an answer with
// no newline takes the safe skip default after maxPromptLineBytes instead of
// growing a buffer or re-prompting forever.
func TestPromptOnExists_OverlongLineSkips(t *testing.T) {
	input := &countingReader{r: io.LimitReader(repeatByteReader('o'), 1<<20)}
	var out bytes.Buffer
	if got := promptOnExists(input, &out, dashboardByName(t, "query")); got != "skip" {
		t.Errorf("over-long answer -> %q, want skip", got)
	}
	if !strings.Contains(out.String(), "input line is longer than 4096 bytes; skipping") {
		t.Errorf("output missing over-long notice:\n%s", out.String())
	}
	if input.n > 2*maxPromptLineBytes {
		t.Errorf("read %d bytes, want at most %d", input.n, 2*maxPromptLineBytes)
	}
}

func TestReconcileDashboard(t *testing.T) {
	hash, title := queryDashFingerprint(t)
	queryDef := dashboardByName(t, "query")

	t.Run("creates when absent", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{{ID: "x", Title: "Unrelated"}}}
		var out bytes.Buffer
		if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "skip"}, &out); err != nil {
			t.Fatal(err)
		}
		if len(c.created) != 1 || len(c.updated) != 0 {
			t.Fatalf("want 1 create/0 update, got %d/%d", len(c.created), len(c.updated))
		}
		// Created body carries a marker with the current content hash.
		var body map[string]interface{}
		_ = json.Unmarshal(c.created[0], &body)
		mk, ok := parseDashboardMarker(body["description"].(string))
		if !ok || mk.hash != hash {
			t.Errorf("created body marker = %+v (ok=%v), want hash %s", mk, ok, hash)
		}
	})

	t.Run("skips when up to date", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "abc", Title: title, Description: markerString("query", "v1", hash)},
		}}
		var out bytes.Buffer
		// overwrite is forced, but an up-to-date match short-circuits before it.
		if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "overwrite"}, &out); err != nil {
			t.Fatal(err)
		}
		if len(c.created) != 0 || len(c.updated) != 0 {
			t.Errorf("up-to-date should be a no-op, got %d create/%d update", len(c.created), len(c.updated))
		}
		if !strings.Contains(out.String(), "up to date") {
			t.Errorf("missing up-to-date message: %q", out.String())
		}
	})

	t.Run("overwrites when stale", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "abc", Title: title, Description: markerString("query", "v0", "deadbeef")},
		}}
		var out bytes.Buffer
		if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "overwrite"}, &out); err != nil {
			t.Fatal(err)
		}
		body, ok := c.updated["abc"]
		if !ok {
			t.Fatalf("expected PUT to id abc, updates=%v", c.updated)
		}
		var parsed map[string]interface{}
		_ = json.Unmarshal(body, &parsed)
		mk, _ := parseDashboardMarker(parsed["description"].(string))
		if mk.hash != hash {
			t.Errorf("overwrite body marker hash = %q, want current %q", mk.hash, hash)
		}
	})

	t.Run("creates renamed copy on new", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "abc", Title: title, Description: markerString("query", "v0", "deadbeef")},
		}}
		var out bytes.Buffer
		if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "new"}, &out); err != nil {
			t.Fatal(err)
		}
		if len(c.created) != 1 || len(c.updated) != 0 {
			t.Fatalf("want 1 create/0 update, got %d/%d", len(c.created), len(c.updated))
		}
		var body map[string]interface{}
		_ = json.Unmarshal(c.created[0], &body)
		if got := body["title"].(string); !strings.HasPrefix(got, title+" (") {
			t.Errorf("new copy title = %q, want disambiguated from %q", got, title)
		}
	})

	t.Run("skips stale when told to skip", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "abc", Title: title, Description: markerString("query", "v0", "deadbeef")},
		}}
		var out bytes.Buffer
		if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "skip"}, &out); err != nil {
			t.Fatal(err)
		}
		if len(c.created) != 0 || len(c.updated) != 0 {
			t.Errorf("skip should be a no-op, got %d create/%d update", len(c.created), len(c.updated))
		}
	})

	t.Run("unmarked existing defaults to skip when headless", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "abc", Title: title, Description: "a hand-made dashboard, no marker"},
		}}
		var out bytes.Buffer
		if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "", interactive: false}, &out); err != nil {
			t.Fatal(err)
		}
		if len(c.created) != 0 || len(c.updated) != 0 {
			t.Errorf("unmarked + headless should skip, got %d create/%d update", len(c.created), len(c.updated))
		}
	})

	t.Run("errors on duplicate titles without id", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "a", Title: title, Description: markerString("query", "v0", "deadbeef")},
			{ID: "b", Title: title, Description: markerString("query", "v0", "deadbeef")},
		}}
		var out bytes.Buffer
		err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "overwrite"}, &out)
		if err == nil || !strings.Contains(err.Error(), "--id") {
			t.Fatalf("want --id disambiguation error, got %v", err)
		}
	})

	t.Run("acts on chosen id among duplicates", func(t *testing.T) {
		dups := func() []ddDashboardSummary {
			return []ddDashboardSummary{
				{ID: "a", Title: title, Description: markerString("query", "v0", "deadbeef")},
				{ID: "b", Title: title, Description: markerString("query", "v0", "deadbeef")},
			}
		}
		t.Run("overwrite", func(t *testing.T) {
			c := &fakeDDClient{dashboards: dups()}
			var out bytes.Buffer
			if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "overwrite", id: "b"}, &out); err != nil {
				t.Fatal(err)
			}
			if _, ok := c.updated["b"]; !ok || len(c.updated) != 1 || len(c.created) != 0 {
				t.Errorf("want only id b updated, got created=%d updated=%v", len(c.created), c.updated)
			}
		})
		t.Run("new", func(t *testing.T) {
			c := &fakeDDClient{dashboards: dups()}
			var out bytes.Buffer
			if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "new", id: "b"}, &out); err != nil {
				t.Fatal(err)
			}
			if len(c.created) != 1 || len(c.updated) != 0 {
				t.Errorf("new should create a copy and not update, got created=%d updated=%v", len(c.created), c.updated)
			}
		})
		t.Run("skip", func(t *testing.T) {
			c := &fakeDDClient{dashboards: dups()}
			var out bytes.Buffer
			if err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "skip", id: "b"}, &out); err != nil {
				t.Fatal(err)
			}
			if len(c.created) != 0 || len(c.updated) != 0 {
				t.Errorf("skip should be a no-op, got created=%d updated=%v", len(c.created), c.updated)
			}
		})
	})

	t.Run("errors when --id misses the single match", func(t *testing.T) {
		c := &fakeDDClient{dashboards: []ddDashboardSummary{
			{ID: "abc", Title: title, Description: markerString("query", "v0", "deadbeef")},
		}}
		var out bytes.Buffer
		err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "overwrite", id: "wrong"}, &out)
		if err == nil || !strings.Contains(err.Error(), "--id") {
			t.Fatalf("want stray --id error, got %v", err)
		}
		if len(c.updated) != 0 {
			t.Errorf("must not act on a non-matching --id, updated=%v", c.updated)
		}
	})

	t.Run("propagates list error", func(t *testing.T) {
		c := &fakeDDClient{listErr: errFakeList}
		var out bytes.Buffer
		err := reconcileDashboard(queryDef, c, reconcileOpts{onExists: "skip"}, &out)
		if err == nil || !strings.Contains(err.Error(), "listing dashboards") {
			t.Fatalf("want wrapped list error, got %v", err)
		}
	})
}

var errFakeList = errors.New("boom")

// TestEmbeddedDashboards_WidgetTypesAreImportable pins widget types to the ones
// we've actually imported — an API-invalid distribution widget passed our
// structure tests but broke the whole dashboard POST in v26.06.4.
func TestEmbeddedDashboards_WidgetTypesAreImportable(t *testing.T) {
	importable := map[string]bool{
		"note": true, "query_value": true, "toplist": true, "timeseries": true,
		// Imported and rendered in the Datadog review copy on 2026-09-20.
		"query_table": true, "group": true,
	}
	for _, d := range shippedDashboards {
		t.Run(d.name, func(t *testing.T) {
			walkDashboardWidgets(t, loadEmbeddedDashboard(t, d), func(w, def map[string]interface{}) {
				typ, _ := def["type"].(string)
				if !importable[typ] {
					t.Errorf("widget %v (%v) uses type %q not in the import-verified allowlist; verify it imports against the Datadog API before adding, then widen this test", w["id"], def["title"], typ)
				}
			})
		})
	}
}

func loadEmbeddedDashboard(t *testing.T, d dashboardDef) map[string]interface{} {
	t.Helper()
	data, err := embeddedDashboards.ReadFile("dashboards/" + d.filename)
	if err != nil {
		t.Fatal(err)
	}
	var dash map[string]interface{}
	if err := json.Unmarshal(data, &dash); err != nil {
		t.Fatal(err)
	}
	return dash
}

func dashboardWidgetObjects(t *testing.T, dash map[string]interface{}) []map[string]interface{} {
	t.Helper()
	raw, ok := dash["widgets"].([]interface{})
	if !ok {
		t.Fatalf("dashboard/group %v widgets has type %T, want array", dash["title"], dash["widgets"])
	}
	var widgets []map[string]interface{}
	for i, value := range raw {
		w, ok := value.(map[string]interface{})
		if !ok {
			t.Fatalf("dashboard/group %v widget at index %d has type %T, want object", dash["title"], i, value)
		}
		widgets = append(widgets, w)
	}
	return widgets
}

func dashboardWidgetDefinition(t *testing.T, w map[string]interface{}) map[string]interface{} {
	t.Helper()
	def, ok := w["definition"].(map[string]interface{})
	if !ok {
		t.Fatalf("widget %v definition has type %T, want object", w["id"], w["definition"])
	}
	return def
}

func walkDashboardWidgets(t *testing.T, dash map[string]interface{}, visit func(map[string]interface{}, map[string]interface{})) {
	t.Helper()
	for _, w := range dashboardWidgetObjects(t, dash) {
		def := dashboardWidgetDefinition(t, w)
		visit(w, def)
		if def["type"] == "group" {
			walkDashboardWidgets(t, def, visit)
		}
	}
}

func TestEmbeddedDashboards_TraceLinkContract(t *testing.T) {
	for _, d := range shippedDashboards {
		t.Run(d.name, func(t *testing.T) {
			dash := loadEmbeddedDashboard(t, d)
			var requiredVariables []string
			for _, value := range dash["template_variables"].([]interface{}) {
				v := value.(map[string]interface{})
				// Pin the whole-variable syntax verified live in review.md. Local
				// tests cannot detect changes in Datadog's expansion behavior.
				// Do not change to key:{{$name.value}}: that forces an existence
				// filter when the selected value is the all-values wildcard.
				requiredVariables = append(requiredVariables, "{{$"+v["name"].(string)+"}}")
			}
			familyLinks, overviewLinks := 0, 0
			walkDashboardWidgets(t, dash, func(w, def map[string]interface{}) {
				isFamily := d.name == "query" && def["type"] == "query_table" && slices.Contains(widgetGroupByFacets(t, def), "@query_log.normalized_query_hash")
				isOverview := d.name == "query" && def["title"] == "Queries over time"
				rawLinks, hasLinks := def["custom_links"]
				links, ok := rawLinks.([]interface{})
				if !isFamily && !isOverview {
					// Existing empty arrays carry no links. Any actual link on an
					// unrecognized widget must be reviewed and added to this contract,
					// including links in nested groups or another shipped dashboard.
					if hasLinks && (!ok || len(links) != 0) {
						t.Errorf("widget %v (%v) carries unreviewed custom_links; extend the trace-link contract before adding links here", w["id"], def["title"])
					}
					return
				}
				if !ok || len(links) != 1 {
					t.Fatalf("widget %v must have exactly one trace link", w["id"])
				}
				link := links[0].(map[string]interface{})
				raw, _ := link["link"].(string)
				u, err := url.Parse(raw)
				if err != nil {
					t.Fatalf("widget %v trace link: %v", w["id"], err)
				}
				q := u.Query()
				// Without live=false, Datadog keeps the length of the range but
				// moves it to end now, so an older range opens the wrong traces.
				if u.Path != "/apm/traces" || q.Get("from_ts") != "{{timestamp_start}}" || q.Get("to_ts") != "{{timestamp_end}}" || q.Get("live") != "false" {
					t.Errorf("widget %v trace link must preserve the widget time range: %s", w["id"], raw)
				}
				wantQuery := "resource_name:query @click_dog.source:span_log " + strings.Join(requiredVariables, " ")
				wantLabel := "View matching traces"
				if isFamily {
					familyLinks++
					wantLabel = "View query family traces"
					wantQuery += " @query_log.normalized_query_hash:{{@query_log.normalized_query_hash.value}}"
					if def["title"] == "Top failing query families" {
						wantQuery += " @query_log.exception_code:{{@query_log.exception_code.value}}"
					}
				} else {
					overviewLinks++
				}
				if q.Get("query") != wantQuery {
					t.Errorf("widget %v trace query = %q, want %q (no SQL preview or forced existence filters)", w["id"], q.Get("query"), wantQuery)
				}
				if link["label"] != wantLabel {
					t.Errorf("widget %v trace link label = %v, want %q", w["id"], link["label"], wantLabel)
				}
				if _, ok := link["override_label"]; ok {
					t.Errorf("widget %v custom link must not combine label and override_label; Datadog rejects that schema", w["id"])
				}
			})
			if d.name == "query" && (familyLinks != 5 || overviewLinks != 1) {
				t.Errorf("checked %d family and %d overview links, want 5 and 1", familyLinks, overviewLinks)
			}
		})
	}
}

// Fixed reflow preserves the coordinates; matching array order also makes the
// import deterministic. Health previously placed lifetime counters first.
func TestEmbeddedDashboards_ImportOrderAndLayout(t *testing.T) {
	for _, d := range shippedDashboards {
		t.Run(d.name, func(t *testing.T) {
			dash := loadEmbeddedDashboard(t, d)
			if dash["reflow_type"] != "fixed" {
				t.Errorf("reflow_type = %v, want fixed to preserve widget coordinates on import", dash["reflow_type"])
			}
			assertDashboardLayout(t, dash)
		})
	}
}

type dashboardWidgetLayout struct {
	x, y, width, height float64
}

func checkedDashboardLayout(t *testing.T, w map[string]interface{}) dashboardWidgetLayout {
	t.Helper()
	l, ok := w["layout"].(map[string]interface{})
	if !ok {
		t.Fatalf("widget %v layout has type %T, want object", w["id"], w["layout"])
	}
	var layout dashboardWidgetLayout
	for _, field := range []struct {
		name string
		dest *float64
	}{
		{"x", &layout.x},
		{"y", &layout.y},
		{"width", &layout.width},
		{"height", &layout.height},
	} {
		value, ok := l[field.name].(float64)
		if !ok {
			t.Fatalf("widget %v layout.%s has type %T, want number", w["id"], field.name, l[field.name])
		}
		*field.dest = value
	}
	return layout
}

func assertDashboardLayout(t *testing.T, dash map[string]interface{}) {
	t.Helper()
	widgets := dashboardWidgetObjects(t, dash)
	var layouts []dashboardWidgetLayout
	for i, w := range widgets {
		l := checkedDashboardLayout(t, w)
		if l.x < 0 || l.y < 0 || l.width <= 0 || l.height <= 0 || l.x+l.width > 12 {
			t.Errorf("widget %v has invalid layout %+v", w["id"], l)
		}
		for j, p := range layouts {
			if j == i-1 && (p.y > l.y || (p.y == l.y && p.x > l.x)) {
				t.Errorf("widget %v precedes %v in layout but follows it in the import array", w["id"], widgets[j]["id"])
			}
			if l.x < p.x+p.width && p.x < l.x+l.width && l.y < p.y+p.height && p.y < l.y+l.height {
				t.Errorf("widgets %v and %v overlap", w["id"], widgets[j]["id"])
			}
		}
		layouts = append(layouts, l)
		def := dashboardWidgetDefinition(t, w)
		if def["type"] == "group" {
			assertDashboardLayout(t, def)
		}
	}
}

// TestCreateDashboards_KeysAreReadNotTyped pins the advice the help text and
// the missing-key error give: both keys are read with read -rs on the line
// that runs the command, never typed after DD_API_KEY= where shell history
// records it. On one line, a shell without bracketed paste cannot hand a
// second pasted line to read as a key.
func TestCreateDashboards_KeysAreReadNotTyped(t *testing.T) {
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "help", args: []string{"-h"}, wantCode: 0},
		{name: "missing keys", args: nil, wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := runCreateDashboards(tc.args, &out, &errOut); code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d; stderr:\n%s", code, tc.wantCode, errOut.String())
			}
			text := out.String() + errOut.String()
			want := "  IFS= read -rs DD_API_KEY && IFS= read -rs DD_APP_KEY && export DD_API_KEY DD_APP_KEY && click-dog create-dashboards\n"
			if !strings.Contains(text, want) {
				t.Errorf("want the line %q in the output, got:\n%s", want, text)
			}
			if n := strings.Count(text, "IFS= read -rs DD_"); n != 2 {
				t.Errorf("want IFS= read -rs twice, on the one line, got %d:\n%s", n, text)
			}
			if strings.Contains(text, "DD_API_KEY=") || strings.Contains(text, "DD_APP_KEY=") {
				t.Errorf("the output has a key typed after NAME=, got:\n%s", text)
			}
		})
	}
}
