package main

import (
	"bytes"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/coltconsulting/click-dog/internal/config"
	"gopkg.in/yaml.v3"
)

func publicDocFiles(t *testing.T) []string {
	t.Helper()
	requireInternalDocs(t)

	files := []string{"README.md", "CONTRIBUTING.md", "SECURITY.md", filepath.Join("dashboards", "README.md")}
	for _, root := range []string{"docs", "www"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if path == filepath.Join("docs", "development") {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(path) {
			case ".md", ".html", ".txt":
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	return files
}

func deliveryContractFiles(t *testing.T) []string {
	t.Helper()

	files := append([]string{}, publicDocFiles(t)...)
	files = append(files,
		"CLAUDE.md",
		"config.yaml.example",
		"export_gate.go",
		"internal/leader/election.go",
		"main.go",
	)
	// The shipped manifests and the templates `deploy kubernetes` renders
	// them from carry the same comments.
	for _, root := range []string{"deploy/kubernetes", "internal/deploy/template"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			switch filepath.Ext(path) {
			case ".md", ".yaml", ".yml", ".tmpl":
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	return files
}

func TestPublicDocs_DoNotLinkExportIgnoredDevelopmentPaths(t *testing.T) {
	for _, path := range publicDocFiles(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		for _, forbidden := range []string{
			"docs/development/",
			"../development/",
			"github.com/coltconsulting/click-dog/issues/18",
			"github.com/coltconsulting/click-dog/issues/19",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s contains public link/reference to unavailable internal target %q", path, forbidden)
			}
		}
	}
}

func TestDeliveryContract_DoesNotPromiseDownstreamDeduplication(t *testing.T) {
	for _, path := range deliveryContractFiles(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.ToLower(string(data))
		for _, forbidden := range []string{
			"effectively-once",
			"backends dedup it away",
			"collectors and backends handle duplicate",
			"collector dedups by",
			"deduplicated downstream by",
			"downstream collectors dedup",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s contains unsupported delivery guarantee %q", path, forbidden)
			}
		}
	}
}

func TestKeeperStartupDocs_QualifyFailurePaths(t *testing.T) {
	for _, path := range deliveryContractFiles(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.ToLower(string(data))
		for _, forbidden := range []string{
			"falls back to standalone mode if keeper is unreachable",
			"if keeper is unreachable at startup, the instance runs in standalone mode",
			"keeper unreachable at startup (standalone fallback)",
			"when keeper was unreachable at startup",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s collapses distinct Keeper startup failures into %q", path, forbidden)
			}
		}
	}
}

func TestFailoverDocs_KeepLookbackRecoveryConditional(t *testing.T) {
	requireInternalDocs(t)

	files := []string{
		"docs/configuration.md",
		"docs/operating.md",
		"docs/development/ha-architecture.md",
	}
	// docs/development is internal-only (export-ignored), so the whole tree is
	// absent from the public archive. When it is absent, skip its files here;
	// the public docs in this list are still checked. When it IS present, a
	// missing file under it is a real regression and still fails below. Decide
	// once from the directory, not per-file, so a deleted file while the tree
	// exists is not mistaken for the public archive. Mirrors
	// TestDomainLanguage_SubcommandsDocumented.
	_, devErr := os.Stat("docs/development")
	developmentPresent := !os.IsNotExist(devErr)
	for _, path := range files {
		if !developmentPresent && strings.HasPrefix(path, "docs/development/") {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.ToLower(string(data))
		for _, forbidden := range []string{
			"session ttl (≤10s)",
			"prevents a failover gap",
			"never a failover gap",
			"no failover gap",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s contains unconditional failover claim %q", path, forbidden)
			}
		}
	}
}

func TestInstallDocs_DoNotPinCommandExamplesToOneRelease(t *testing.T) {
	requireInternalDocs(t)

	pinned := regexp.MustCompile(`(?m)(?:VERSION=|-v[ \t]+|click_dog_version=)v?[0-9]{2}\.[0-9]{2}\.[0-9]+`)
	for _, path := range []string{
		"docs/install.md",
		"docs/updating.md",
		"docs/verify-releases.md",
		"docs/ansible.md",
		"docs/kubernetes.md",
		"docs/docker.md",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if match := pinned.Find(data); match != nil {
			t.Fatalf("%s pins a command example to %q; resolve latest or use a VERSION variable", path, match)
		}
	}
}

func TestKubernetesExample_DefinesReadonly2Profile(t *testing.T) {
	data, err := os.ReadFile("deploy/kubernetes/clickhouse-operator-spanlog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, required := range []string{
		"click_dog_readonly/readonly: 2",
		"click_dog_monitor/profile: click_dog_readonly",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("Kubernetes ClickHouse example is missing %q", required)
		}
	}
	if strings.Contains(text, "click_dog_monitor/profile: readonly") {
		t.Error("Kubernetes ClickHouse example uses the built-in readonly=1 profile")
	}
}

func TestAnalyzeQueriesDocs_ListEveryFlag(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runAnalyzeQueries([]string{"-help"}, &out, &errOut); code != 0 {
		t.Fatalf("analyze queries -help exit code = %d, want 0", code)
	}

	requireInternalDocs(t)

	docs, err := os.ReadFile("docs/query-analysis.md")
	if err != nil {
		t.Fatal(err)
	}
	helpFlag := regexp.MustCompile(`(?m)^  -([a-z][a-z-]*)`)
	for _, match := range helpFlag.FindAllStringSubmatch(errOut.String(), -1) {
		name := match[1]
		if !bytes.Contains(docs, []byte("-"+name+"`")) {
			t.Errorf("docs/query-analysis.md does not list analyze queries flag -%s", name)
		}
	}
}

func TestDatadogDashboardCatalog_DocumentedFromQueryAnalysis(t *testing.T) {
	want := map[string]string{
		"query":    "datadog-query-analysis.json",
		"activity": "datadog-user-activity.json",
		"health":   "datadog-clickdog-health.json",
	}
	if got := len(shippedDashboards); got != len(want) {
		t.Fatalf("shipped dashboard count = %d, want %d", got, len(want))
	}

	requireInternalDocs(t)

	docs, err := os.ReadFile("docs/query-analysis.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(docs)
	for _, dashboard := range shippedDashboards {
		filename, ok := want[dashboard.name]
		if !ok {
			t.Errorf("unexpected shipped dashboard selector %q", dashboard.name)
			continue
		}
		if dashboard.filename != filename {
			t.Errorf("dashboard %q filename = %q, want %q", dashboard.name, dashboard.filename, filename)
		}
		if selector := "--dashboard " + dashboard.name; !strings.Contains(text, selector) {
			t.Errorf("docs/query-analysis.md does not document %q", selector)
		}
		delete(want, dashboard.name)
	}
	if len(want) > 0 {
		t.Errorf("shipped dashboard selectors missing: %v", want)
	}

	for _, required := range []string{
		"Application Query Analysis",
		"Exported User Activity",
		"default `all` selection",
		"provisions all three",
		"not a compliance or audit log",
		"click_dog.query_operation_supported",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("docs/query-analysis.md missing dashboard contract wording %q", required)
		}
	}
}

func TestDatadogDashboardCatalog_InstallSurfacesDocumentAllThree(t *testing.T) {
	surfaces := []struct {
		path  string
		start string
		end   string
	}{
		{path: "docs/install.md", start: "### Dashboards and local reports", end: "\n## Use `click-dog` from now on"},
		{path: "deploy/install.sh", start: `echo "  Next steps:"`, end: "    else"},
	}
	for _, surface := range surfaces {
		t.Run(surface.path, func(t *testing.T) {
			if strings.HasPrefix(surface.path, "docs/") {
				requireInternalDocs(t)
			}
			data, err := os.ReadFile(surface.path)
			if err != nil {
				t.Fatal(err)
			}
			wholeFile := string(data)
			start := strings.Index(wholeFile, surface.start)
			if start < 0 {
				t.Fatalf("%s missing dashboard guidance start marker %q", surface.path, surface.start)
			}
			section := wholeFile[start:]
			end := strings.Index(section, surface.end)
			if end < 0 {
				t.Fatalf("%s missing dashboard guidance end marker %q", surface.path, surface.end)
			}
			text := strings.Join(strings.Fields(section[:end]), " ")
			for _, required := range []string{
				"three",
				"Application Query Analysis",
				"Exported User Activity",
				"Health",
				"click-dog create-dashboards",
			} {
				if !strings.Contains(text, required) {
					t.Errorf("%s does not document the full dashboard catalog: missing %q", surface.path, required)
				}
			}
			for _, stale := range []string{"creates two", "query-analysis and health dashboards"} {
				if strings.Contains(text, stale) {
					t.Errorf("%s retains stale dashboard wording %q", surface.path, stale)
				}
			}
		})
	}
}

func TestDatadogActivityCompatibilityDocs_DescribeDependentWidgetDegradation(t *testing.T) {
	requireInternalDocs(t)

	requiredByPath := map[string][]string{
		"docs/query-analysis.md": {
			"Other query-log attributes remain on eligible enriched spans",
			"dashboard widgets that filter or group by operation/access type can be empty",
			"user-to-database and user-to-table relationship tables",
		},
		"openspec/specs/datadog-dashboards/spec.md": {
			"underlying user, database, and table attributes SHALL remain available on eligible enriched spans",
			"dashboard widgets that also filter or group by operation/access type MAY be empty",
			"user-to-database and user-to-table relationship tables",
		},
	}
	for path, required := range requiredByPath {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(strings.Fields(string(data)), " ")
			for _, phrase := range required {
				if !strings.Contains(text, phrase) {
					t.Errorf("%s missing compatibility wording %q", path, phrase)
				}
			}
		})
	}

	spanSpec, err := os.ReadFile("openspec/specs/span-attributes/spec.md")
	if err != nil {
		t.Fatal(err)
	}
	spanSpecText := strings.Join(strings.Fields(string(spanSpec)), " ")
	if !strings.Contains(spanSpecText, "A failed probe, zero discovered replicas, or mixed-version cluster") {
		t.Error("span-attributes spec does not exhaustively document operation capability disable conditions")
	}
}

func TestDatadogManualImport_ListsEveryShippedDashboardFile(t *testing.T) {
	for _, path := range []string{"docs/integrations/datadog/dashboards.md", "dashboards/README.md"} {
		t.Run(path, func(t *testing.T) {
			if strings.HasPrefix(path, "docs/") {
				requireInternalDocs(t)
			}
			docs, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text := string(docs)
			start := strings.Index(text, "Option 2: Datadog API")
			if start < 0 {
				t.Fatalf("%s missing manual API import section", path)
			}
			section := text[start:]
			// The import loop's block, after the one that reads the keys.
			loop := strings.Index(section, "for dashboard in")
			if loop < 0 {
				t.Fatalf("%s manual API import section has no import loop", path)
			}
			codeStart := strings.LastIndex(section[:loop], "```bash")
			if codeStart < 0 {
				t.Fatalf("%s manual API import section missing bash block", path)
			}
			codeStart += len("```bash")
			codeEnd := strings.Index(section[codeStart:], "```")
			if codeEnd < 0 {
				t.Fatalf("%s manual API import bash block is not closed", path)
			}
			manualImport := section[codeStart : codeStart+codeEnd]
			// The section reads the keys itself, and curl takes them on
			// standard input, never in its arguments.
			if !strings.Contains(section[:loop], "IFS= read -rs DD_API_KEY && IFS= read -rs DD_APP_KEY") {
				t.Errorf("%s manual API import does not read the keys before the loop", path)
			}
			if !strings.Contains(manualImport, "-H @-") {
				t.Errorf("%s manual import does not pass the key headers on standard input", path)
			}
			for _, dashboard := range shippedDashboards {
				if !strings.Contains(manualImport, dashboard.filename) {
					t.Errorf("%s manual import does not list %q", path, dashboard.filename)
				}
			}
		})
	}
}

// The homepage privacy card names the values filters.query_text_mode accepts.
// It once said "normalized", which the config rejects.
func TestHomepage_PrivacyCardNamesQueryTextModes(t *testing.T) {
	requireInternalSite(t)

	home, err := os.ReadFile("www/home.html")
	if err != nil {
		t.Fatal(err)
	}
	text := string(home)
	start := strings.Index(text, "<h3>Query-text privacy</h3>")
	if start < 0 {
		t.Fatal("homepage has no Query-text privacy card")
	}
	end := strings.Index(text[start:], "</article>")
	if end < 0 {
		t.Fatal("homepage Query-text privacy card is not closed")
	}
	card := text[start : start+end]
	for _, mode := range []config.QueryTextMode{
		config.QueryTextModeNormalizedOnly,
		config.QueryTextModeRedacted,
		config.QueryTextModeRaw,
		config.QueryTextModeNone,
	} {
		want := "<code>" + string(mode) + "</code>"
		if !strings.Contains(card, want) {
			t.Errorf("homepage Query-text privacy card does not name %s", want)
		}
	}
}

// The homepage names the dashboard; the caveat that it is not an audit log
// lives with the dashboard itself and its documentation page.
func TestExportedUserActivity_IsDiscoverable(t *testing.T) {
	t.Run("site", func(t *testing.T) {
		requireInternalSite(t)

		home, err := os.ReadFile("www/home.html")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(home), "exported user activity") {
			t.Error("homepage does not make exported user activity discoverable")
		}
	})

	t.Run("dashboard documentation", func(t *testing.T) {
		requireInternalDocs(t)

		page, err := os.ReadFile("docs/integrations/datadog/dashboards.md")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(strings.Fields(string(page)), " "), "This dashboard is not an audit log") {
			t.Error("dashboard documentation no longer says the activity dashboard is not an audit log")
		}
	})

	t.Run("documentation", func(t *testing.T) {
		requireInternalDocs(t)

		overview, err := os.ReadFile("docs/overview.md")
		if err != nil {
			t.Fatal(err)
		}
		overviewText := strings.Join(strings.Fields(string(overview)), " ")
		if !strings.Contains(overviewText, "exported user activity") {
			t.Error("documentation overview does not make exported user activity discoverable")
		}
	})
}

func TestResilienceDocs_UseCurrentBackoffLogFormat(t *testing.T) {
	requireInternalDocs(t)

	for _, path := range []string{"docs/resilience.md", "docs/troubleshooting.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if strings.Contains(string(data), "Backoff increased to") {
			t.Errorf("%s documents the pre-format-change backoff log message", path)
		}
	}
}

func TestAuditedOperatorContracts_AreDocumented(t *testing.T) {
	requireInternalDocs(t)

	required := map[string][]string{
		"docs/configuration.md": {
			"omitting `monitor:` is not a valid scheduled-mode config",
			"Unknown keys are errors",
			"uses the host's system trust roots",
		},
		"docs/filtering.md": {
			"Configuration loading compiles every `blacklist_queries` expression",
			"a trace with any query that matches is dropped whole, child spans included",
		},
		"docs/integrations/generic-otlp.md": {
			"3,500,000 bytes (3.5 MB)",
			"`ResourceExhausted`",
			"returns no accepted span keys",
		},
		"docs/integrations/splunk-hec.md": {
			"appends `/services/collector/event`",
			"does not request or poll Splunk indexer acknowledgements",
			"fixed 30-second timeout",
			"does **not** validate the token",
		},
		"docs/observability.md": {
			"at most four sends in flight",
			"There is no waiting queue",
			"uses a synchronous send during graceful signal handling",
			"A degraded-mode canary does not advance `click_dog_last_success_timestamp_seconds`",
			"A successful degraded-mode canary is not recorded as a cycle in `/status`",
		},
		"docs/span-attributes.md": {
			"A direct attribute therefore wins",
			"Values larger than 64 KiB are silently skipped",
		},
		"docs/install.md": {
			"does not preflight it",
			"it deletes both destination files",
			"systemd-only",
		},
		"docs/updating.md": {
			"20 most recent **public** GitHub Releases",
		},
	}

	for path, phrases := range required {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		for _, phrase := range phrases {
			if !strings.Contains(text, phrase) {
				t.Errorf("%s is missing audited operator contract %q", path, phrase)
			}
		}
	}
}

func TestConfigSourceComments_DoNotRestoreStaleSemantics(t *testing.T) {
	data, err := os.ReadFile("internal/config/config.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, stale := range []string{
		"Log rotation settings (only when log_file is set)",
		"Skip queries with SQL text > this many characters (0 = no limit, default: 100000)",
	} {
		if strings.Contains(text, stale) {
			t.Errorf("internal/config/config.go contains stale comment %q", stale)
		}
	}
}

// TestMonitorMaxQueryLengthDocs_ScopeToQueryLogFetch pins the documented scope
// of monitor.max_query_length to where the predicate actually lives. The
// length(query) filter is built only by queryLogBuilder.addDurationFilters, so
// it reaches the backfill and analyze query_log fetches and never the
// scheduled span-log fetch; on that path the key only bounds the enriched
// query_log.normalized_query attribute. Docs have twice drifted toward
// promising a fetch-time exclusion that scheduled mode does not perform.
func TestMonitorMaxQueryLengthDocs_ScopeToQueryLogFetch(t *testing.T) {
	reader, err := os.ReadFile("internal/clickhouse/reader.go")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(reader), "length(query) <= ?"); got != 1 {
		t.Fatalf("length(query) predicate occurs %d times in internal/clickhouse/reader.go, want 1; "+
			"if a span-log length filter was added, update docs/filtering.md and "+
			"docs/integrations/generic-otlp.md before changing this test", got)
	}

	// The predicate reaches only the builders that call addDurationFilters with
	// a positive length: backfill's slowQueries* pair. analyze trace's
	// recentQueryCandidates passes 0, which skips it.
	// The analyze queries family rollups take no MaxQueryLength at all, so the
	// docs must not fold them into a blanket "analyze" claim.
	if strings.Contains(string(reader), "MaxQueryLength") {
		opts := string(reader)
		start := strings.Index(opts, "type QueryFamilyRollupOptions struct {")
		if start < 0 {
			t.Fatal("QueryFamilyRollupOptions not found in internal/clickhouse/reader.go")
		}
		end := strings.Index(opts[start:], "\n}")
		if end < 0 {
			t.Fatal("could not delimit QueryFamilyRollupOptions")
		}
		if strings.Contains(opts[start:start+end], "MaxQueryLength") {
			t.Error("QueryFamilyRollupOptions gained a MaxQueryLength field; " +
				"docs/filtering.md and docs/integrations/generic-otlp.md say the " +
				"family rollups do not take this key")
		}
	}

	requireInternalDocs(t)

	for path, phrases := range map[string][]string{
		"docs/filtering.md": {
			"| `monitor.max_query_length` | Backfill's `query_log` read |",
			"`monitor.max_query_length` never drops a live span",
			"The `analyze queries` family rollups do not take this key",
		},
		"docs/integrations/generic-otlp.md": {
			"Scheduled mode does not apply that predicate to the span-log fetch",
			"the `analyze queries` family rollups do not take the key at all",
		},
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		for _, phrase := range phrases {
			if !strings.Contains(text, phrase) {
				t.Errorf("%s is missing the monitor.max_query_length scope contract %q", path, phrase)
			}
		}
	}

	for path, stale := range map[string]string{
		"docs/filtering.md":                 "| `monitor.max_query_length` | During ClickHouse query |",
		"docs/integrations/generic-otlp.md": "`monitor.max_query_length` applies to scheduled/live fetch",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		if strings.Contains(text, stale) {
			t.Errorf("%s restates the unscoped fetch-time claim %q", path, stale)
		}
	}
}

func TestReadmeQuickStart_UsesMinimalConfig(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	sectionStart := strings.Index(text, "## Quick Start")
	if sectionStart < 0 {
		t.Fatal("README.md is missing the Quick Start section")
	}
	fenceStart := strings.Index(text[sectionStart:], "```yaml\n")
	if fenceStart < 0 {
		t.Fatal("README.md Quick Start is missing its YAML block")
	}
	fenceStart += sectionStart + len("```yaml\n")
	fenceEnd := strings.Index(text[fenceStart:], "\n```")
	if fenceEnd < 0 {
		t.Fatal("README.md Quick Start YAML block is not closed")
	}
	quickStart := text[fenceStart : fenceStart+fenceEnd]

	for _, routineDefault := range []string{"port", "username", "service_name", "enabled", "check_interval_s", "log_level"} {
		pattern := regexp.MustCompile(`(?m)^\s*` + routineDefault + `:`)
		if pattern.MatchString(quickStart) {
			t.Errorf("README.md Quick Start exposes routine default %q", routineDefault)
		}
	}

	configPath := filepath.Join(t.TempDir(), "click-dog.yaml")
	if err := os.WriteFile(configPath, []byte(quickStart+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLICKHOUSE_PASSWORD", "test-secret")
	if _, err := config.LoadConfig(configPath); err != nil {
		t.Fatalf("README.md Quick Start config must load and validate: %v\n%s", err, quickStart)
	}
}

func yamlLeafPaths(t *testing.T, label string, data []byte) map[string]bool {
	t.Helper()

	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse %s as YAML: %v", label, err)
	}
	paths := make(map[string]bool)
	var walk func(*yaml.Node, string)
	walk = func(node *yaml.Node, prefix string) {
		switch node.Kind {
		case yaml.DocumentNode:
			for _, child := range node.Content {
				walk(child, prefix)
			}
		case yaml.MappingNode:
			for index := 0; index < len(node.Content); index += 2 {
				key, value := node.Content[index], node.Content[index+1]
				path := key.Value
				if prefix != "" {
					path = prefix + "." + path
				}
				if value.Kind == yaml.ScalarNode {
					paths[path] = true
				} else {
					walk(value, path)
				}
			}
		case yaml.SequenceNode:
			path := prefix + "[]"
			for _, child := range node.Content {
				if child.Kind == yaml.ScalarNode {
					paths[path] = true
				} else {
					walk(child, path)
				}
			}
		}
	}
	walk(&document, "")
	return paths
}

func TestHomeQuickStart_ShowsThreeConfigViews(t *testing.T) {
	requireInternalSite(t)

	data, err := os.ReadFile("www/home.html")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	stripTags := regexp.MustCompile(`<[^>]+>`)
	extractConfig := func(t *testing.T, view string) string {
		t.Helper()
		panel := regexp.MustCompile(`(?s)<div class="config-panel[^"]*" id="config-` + view + `">(.*?)</div>`).FindStringSubmatch(text)
		if panel == nil {
			t.Fatalf("homepage is missing the %s configuration panel", view)
		}
		block := regexp.MustCompile(`(?s)<pre class="code">(.*?)</pre>`).FindStringSubmatch(panel[1])
		if block == nil {
			t.Fatalf("homepage %s panel is missing its config block", view)
		}
		return strings.TrimSpace(html.UnescapeString(stripTags.ReplaceAllString(block[1], ""))) + "\n"
	}
	tempDir := t.TempDir()
	t.Setenv("CLICKHOUSE_PASSWORD", "test-secret")
	for _, view := range []struct {
		name      string
		queryMode config.QueryTextMode
		password  string
	}{
		{"starter", config.QueryTextModeNormalizedOnly, "test-secret"},
		{"minimal", config.QueryTextModeNormalizedOnly, ""},
	} {
		t.Run(view.name, func(t *testing.T) {
			plainConfig := extractConfig(t, view.name)
			configPath := filepath.Join(tempDir, view.name+".yaml")
			if err := os.WriteFile(configPath, []byte(plainConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(configPath)
			if err != nil {
				t.Fatalf("homepage config must load and validate: %v\n%s", err, plainConfig)
			}
			if cfg.Filters.EffectiveQueryTextMode() != view.queryMode || cfg.ClickHouse.Password != view.password {
				t.Error("homepage config must match its stated query-text and authentication choices")
			}
			if !cfg.Monitor.Enabled || cfg.Monitor.CheckIntervalS != 30 || cfg.ClickHouse.Port != 9000 {
				t.Error("homepage config must work with the scheduled-mode, polling, and port defaults")
			}
			paths := yamlLeafPaths(t, "homepage "+view.name, []byte(plainConfig))
			wantPaths := map[string]bool{
				"clickhouse.host":                    true,
				"exporters.otel[].collector_address": true,
				"monitor.min_trace_duration_ms":      true,
			}
			if view.name == "starter" {
				wantPaths["clickhouse.password"] = true
			}
			for path := range wantPaths {
				if !paths[path] {
					t.Errorf("homepage config is missing %s", path)
				}
			}
			for path := range paths {
				if !wantPaths[path] {
					t.Errorf("homepage config includes optional or defaulted field %s", path)
				}
			}
		})
	}
	plainAdvanced := extractConfig(t, "advanced")
	// The collector CA sits where the installer, Ansible, and the Kubernetes
	// manifests put it, so the sample matches every documented install.
	if !strings.Contains(plainAdvanced, "ca_cert: /etc/click-dog/tls/ca.pem") {
		t.Error("homepage advanced config must use the documented collector CA path /etc/click-dog/tls/ca.pem")
	}

	clickHouseCA := filepath.Join(tempDir, "clickhouse-ca.pem")
	otelCA := filepath.Join(tempDir, "otel-ca.pem")
	for _, caPath := range []string{clickHouseCA, otelCA} {
		if err := os.WriteFile(caPath, []byte("test TLS material\n"), 0o600); err != nil {
			t.Fatalf("write advanced config TLS fixture: %v", err)
		}
	}
	plainAdvanced = strings.ReplaceAll(plainAdvanced, "/etc/click-dog/clickhouse-ca.pem", clickHouseCA)
	plainAdvanced = strings.ReplaceAll(plainAdvanced, "/etc/click-dog/tls/ca.pem", otelCA)
	advancedConfigPath := filepath.Join(tempDir, "click-dog-advanced.yaml")
	if err := os.WriteFile(advancedConfigPath, []byte(plainAdvanced), 0o600); err != nil {
		t.Fatalf("write extracted advanced homepage config: %v", err)
	}
	advancedCfg, err := config.LoadConfig(advancedConfigPath)
	if err != nil {
		t.Fatalf("homepage advanced config must load and validate: %v\n%s", err, plainAdvanced)
	}
	// 9000 is ClickHouse's plaintext native port; a TLS client there fails
	// its handshake. `click-dog init --ch-secure` renders 9440.
	if advancedCfg.ClickHouse.Secure && advancedCfg.ClickHouse.Port != 9440 {
		t.Errorf("homepage advanced config sets clickhouse.secure: true on port %d; the native TLS port is 9440", advancedCfg.ClickHouse.Port)
	}
	productionProfile, err := os.ReadFile("examples/click-dog-production.yaml")
	if err != nil {
		t.Fatal(err)
	}
	profilePaths := yamlLeafPaths(t, "production profile", productionProfile)
	advancedPaths := yamlLeafPaths(t, "homepage advanced config", []byte(plainAdvanced))
	tlsExtras := map[string]bool{
		"clickhouse.secure":        true,
		"clickhouse.ca_cert":       true,
		"exporters.otel[].secure":  true,
		"exporters.otel[].ca_cert": true,
	}
	var missing, unexpected []string
	// This comparison is intentionally bidirectional: the advanced homepage
	// view is the complete production profile, not an illustrative subset.
	for path := range profilePaths {
		if !advancedPaths[path] {
			missing = append(missing, path)
		}
	}
	for path := range advancedPaths {
		if !profilePaths[path] && !tlsExtras[path] {
			unexpected = append(unexpected, path)
		}
	}
	for path := range tlsExtras {
		if !advancedPaths[path] {
			missing = append(missing, path+" (TLS extension)")
		}
	}
	sort.Strings(missing)
	sort.Strings(unexpected)
	if len(missing) > 0 || len(unexpected) > 0 {
		t.Errorf("homepage advanced config drifted from the production profile: missing=%v unexpected=%v", missing, unexpected)
	}

	// mTLS client certificates exist only for OTLP exporters; the ClickHouse
	// and Keeper connections take a CA at most. Any sentence on the page that
	// names mTLS must not also name the source side.
	sourceSide := regexp.MustCompile(`(?i)\b(source|clickhouse|keeper)\b`)
	for _, sentence := range regexp.MustCompile(`[^.<>]*\bmTLS\b[^.<>]*`).FindAllString(text, -1) {
		if sourceSide.MatchString(sentence) {
			t.Errorf("homepage must not claim mTLS for the ClickHouse source connection: %q", strings.TrimSpace(sentence))
		}
	}

	for _, configPath := range []string{
		"data-config-switcher",
		`<h3 class="config-panel-title">Starter config</h3>`,
		`<h3 class="config-panel-title">Minimal config</h3>`,
		`<h3 class="config-panel-title">Advanced config</h3>`,
		"/configuration/#validate-and-run",
		"/examples/click-dog-production.yaml",
		"/configuration/",
	} {
		if !strings.Contains(text, configPath) {
			t.Errorf("homepage is missing configuration path %q", configPath)
		}
	}

	openingTag := func(marker string) string {
		t.Helper()
		markerStart := strings.Index(text, marker)
		if markerStart < 0 {
			t.Fatalf("homepage is missing %q", marker)
		}
		start := strings.LastIndex(text[:markerStart], "<")
		if start < 0 {
			t.Fatalf("homepage marker %q is not inside a tag", marker)
		}
		end := strings.Index(text[start:], ">")
		if end < 0 {
			t.Fatalf("homepage tag starting with %q is not closed", marker)
		}
		return text[start : start+end+1]
	}
	staticControls := map[string]string{
		"switcher":       openingTag("data-config-switcher"),
		"starter tab":    openingTag(`id="config-tab-starter"`),
		"minimal tab":    openingTag(`id="config-tab-minimal"`),
		"advanced tab":   openingTag(`id="config-tab-advanced"`),
		"starter panel":  openingTag(`id="config-starter"`),
		"minimal panel":  openingTag(`id="config-minimal"`),
		"advanced panel": openingTag(`id="config-advanced"`),
	}
	for name, tag := range staticControls {
		for _, enhancedOnly := range []string{" role=", " aria-", " tabindex=", " hidden"} {
			if strings.Contains(tag, enhancedOnly) {
				t.Errorf("homepage no-JavaScript %s exposes enhanced-only state %q", name, enhancedOnly)
			}
		}
	}
}

func TestHomeInstallPath_ProvidesInstallerVerification(t *testing.T) {
	requireInternalSite(t)

	home, err := os.ReadFile("www/home.html")
	if err != nil {
		t.Fatal(err)
	}
	hero := regexp.MustCompile(`(?s)<header class="hero">.*?</header>`).Find(home)
	if hero == nil {
		t.Fatal("homepage is missing its hero")
	}
	if !regexp.MustCompile(`<a\b[^>]*href="/install/"[^>]*>Get started</a>`).Match(hero) {
		t.Fatal("homepage Get started action must lead to the install guide")
	}
	guide, err := os.ReadFile("docs/install.md")
	if err != nil {
		t.Fatal(err)
	}
	quickStart := strings.SplitN(string(guide), "## Prerequisites", 2)[0]
	if !strings.Contains(quickStart, "https://github.com/coltconsulting/click-dog/releases/latest/download/install.sh") {
		t.Error("install quick start is missing the release installer download")
	}
	if !regexp.MustCompile(`\[[^\]]+\]\(verify-releases\.md#authenticate-installsh-before-sudo\)`).MatchString(quickStart) {
		t.Error("install quick start must link to bootstrap verification instructions")
	}
}

// obsoleteCommercialActions are retired CTAs (and the retired support-page
// anchor) that must not resurface on any public doc or site surface.
var obsoleteCommercialActions = []string{
	"Book a session",
	"Book%20a%20Click-Dog%20setup%20session",
	"Click-Dog%20commercial%20support%20request",
	"#commercial-support",
}

// assertCommercialSurface checks one file for the production-support content
// it must carry and for retired commercial references, returning the text for
// follow-up assertions.
func assertCommercialSurface(t *testing.T, path string, required []string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data)
	for _, want := range required {
		if !strings.Contains(text, want) {
			t.Errorf("%s is missing production-support content %q", path, want)
		}
	}
	for _, obsolete := range obsoleteCommercialActions {
		if strings.Contains(text, obsolete) {
			t.Errorf("%s still contains retired commercial reference %q", path, obsolete)
		}
	}
	return text
}

func templateBlock(t *testing.T, source, name string) string {
	t.Helper()
	startMarker := `{% block ` + name + ` %}`
	start := strings.Index(source, startMarker)
	if start < 0 {
		t.Fatalf("docs template is missing the %s block", name)
	}
	end := strings.Index(source[start:], `{% endblock %}`)
	if end < 0 {
		t.Fatalf("docs template %s block is not closed", name)
	}
	return source[start : start+end]
}

func TestCommercialSupport_IsDiscoverableAcrossSite(t *testing.T) {
	requireInternalSite(t)

	// href= with the closing quote pins the anchor-free destination; a bare
	// "/support/" substring would still match a stale deep link.
	assertCommercialSurface(t, "www/home.html", []string{
		`href="/support/"`,
		"maintainer",
	})
	main := assertCommercialSurface(t, "www/main.html", []string{
		`href="{{ 'support/' | url }}"`,
		"maintainer",
		`{% block announce %}`,
		"cd-announcement__support",
		`{% block content %}`,
		"cd-docs-cta",
	})
	for _, name := range []string{"announce", "content"} {
		block := templateBlock(t, main, name)
		if !strings.Contains(block, "hide_global_support_cta") {
			t.Errorf("docs template %s block does not honor the page's global-support suppression flag", name)
		}
		if strings.Contains(block, "page.url") {
			t.Errorf("docs template %s block uses a route-specific support guard instead of page metadata", name)
		}
	}

	for _, path := range publicDocFiles(t) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		for _, obsolete := range obsoleteCommercialActions {
			if strings.Contains(text, obsolete) {
				t.Errorf("%s still contains retired commercial reference %q", path, obsolete)
			}
		}
	}
}

func TestSupportPage_CarriesProductionSupportBrand(t *testing.T) {
	requireInternalDocs(t)

	support := assertCommercialSurface(t, "docs/support.md", []string{
		"Click-Dog Production Support",
		"What production support covers",
		"cd-support-intro__marker",
		"maintainer",
		"Colin Taylor, Click-Dog's creator and maintainer",
		"contracted and provided by",
		"Colt Consulting Ltd",
		"Discuss%20a%20Click-Dog%20deployment",
		"Discuss a deployment",
		"response-time commitment",
	})
	if !strings.Contains(support, "hide_global_support_cta: true") {
		t.Error("support page must suppress the global end-of-page prompt it would otherwise duplicate")
	}
	if got := strings.Count(support, "?subject="); got != 1 {
		t.Errorf("support page has %d pre-addressed mailto actions, want 1", got)
	}

	assertCommercialSurface(t, "docs/overview.md", []string{
		"[Production Support](support.md)",
	})
}

// TestReadme_LinksProductionSupport runs without the site gate: the README
// ships to the public repository, where www/ is export-ignored and the site
// contract tests are skipped.
func TestReadme_LinksProductionSupport(t *testing.T) {
	assertCommercialSurface(t, "README.md", []string{
		"[Production Support](https://click-dog.com/support/)",
		"maintainer",
	})
}

// assertStandardInstallPath enforces the checksum-verified bootstrap contract
// on one install-facing document and returns its text so callers can layer
// document-specific checks without re-reading. A non-empty section scopes the
// chained-command assertions to that heading's own body — cut at its first
// subheading or sibling so another example cannot mask deletion of the
// canonical block. The wording assertions stay document-wide: the flags table
// and prose satisfy them legitimately. forbidDetailedVerify asserts the
// document links to the optional cosign procedure instead of duplicating it.
func assertStandardInstallPath(t *testing.T, path, section string, forbidDetailedVerify bool) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data)

	commandScope := text
	commandLabel := path
	if section != "" {
		start := strings.Index(text, section)
		if start < 0 {
			t.Fatalf("%s is missing the %q section", path, section)
		}
		body := text[start+len(section):]
		if next := regexp.MustCompile(`(?m)^#{2,3} `).FindStringIndex(body); next != nil {
			body = body[:next[0]]
		}
		commandScope = body
		commandLabel = path + " (" + section + ")"
	}
	for _, required := range []string{
		"releases/latest/download/install.sh -o install.sh",
		"sudo bash install.sh",
	} {
		if !strings.Contains(commandScope, required) {
			t.Errorf("%s must show the standard checksum-verified install path: missing %q", commandLabel, required)
		}
	}
	chainedInstall := regexp.MustCompile(`releases/latest/download/install\.sh -o install\.sh\s*&&\s*\n\s*sudo bash install\.sh`)
	if !chainedInstall.MatchString(commandScope) {
		t.Errorf("%s must chain download success to root execution", commandLabel)
	}

	for _, required := range []string{"checksum", "--dangerously-ignore-cosign"} {
		if !strings.Contains(text, required) {
			t.Errorf("%s must document checksum verification and its cosign escape hatch: missing %q", path, required)
		}
	}
	optionalCosign := regexp.MustCompile(`(?is)cosign.{0,160}recommended,\s+not\s+required`)
	if !optionalCosign.MatchString(text) {
		t.Errorf("%s must state that cosign is recommended, not required", path)
	}
	if regexp.MustCompile(`(?m)^\s*less install\.sh\s*$`).MatchString(text) {
		t.Errorf("%s presents visual inspection as an installation step", path)
	}
	if forbidDetailedVerify && strings.Contains(text, "cosign verify-blob") {
		t.Errorf("%s should link to the detailed optional bootstrap verification instead of duplicating it", path)
	}
	return text
}

// Ungated: the README ships in the public export, where it is the primary
// install document, so its bootstrap contract must run on both trees.
func TestReadmeInstallerBootstrap_IsVerified(t *testing.T) {
	assertStandardInstallPath(t, "README.md", "", true)
}

func TestInstallerBootstrap_IsVerifiedAndInstallRolesAreClear(t *testing.T) {
	requireInternalDocs(t)

	installGuideText := assertStandardInstallPath(t, "docs/install.md", "## Quick start", true)
	verifyText, err := os.ReadFile("docs/verify-releases.md")
	if err != nil {
		t.Fatal(err)
	}

	optionalHeading := strings.Index(string(verifyText), "## Authenticate `install.sh` before sudo")
	if optionalHeading < 0 {
		t.Fatal("release verification guide is missing authenticated bootstrap procedure")
	}
	optionalProcedure := string(verifyText)[optionalHeading:]
	for _, required := range []string{
		"(\n  set -euo pipefail",
		"set -euo pipefail",
		"cosign verify-blob",
		`matches == 1`,
		"sha256sum -c install.sh.sha256",
		"shasum -a 256 -c install.sh.sha256",
		"Only after both verification commands exit zero",
	} {
		if !strings.Contains(optionalProcedure, required) {
			t.Errorf("optional bootstrap verification must fail closed and be portable: missing %q", required)
		}
	}
	signatureCheck := strings.Index(optionalProcedure, "cosign verify-blob")
	installerCheck := strings.Index(optionalProcedure, `matches == 1`)
	rootInstruction := strings.Index(optionalProcedure, "Only after both verification commands exit zero")
	if signatureCheck < 0 || installerCheck < 0 || rootInstruction < 0 ||
		signatureCheck >= installerCheck || installerCheck >= rootInstruction {
		t.Error("optional bootstrap procedure must authenticate the manifest and installer before recommending root execution")
	}

	for _, required := range []string{
		"standard guided installation",
		"Unattended install",
		"`--systemd` is present",
		"sudo -u click-dog /usr/local/bin/click-dog check --config /etc/click-dog/click-dog.yaml",
		"sudo -u click-dog /usr/local/bin/click-dog validate --config /etc/click-dog/click-dog.yaml",
		"without connecting",
		"install.sh` is not copied",
		"sudo /usr/local/bin/click-dog deploy uninstall",
		"does **not** modify ClickHouse",
	} {
		if !strings.Contains(installGuideText, required) {
			t.Errorf("install guide must explain installer roles and checks: missing %q", required)
		}
	}
}

func TestOperationModes_DeployIncludesInstalledLifecycle(t *testing.T) {
	requireInternalDocs(t)

	text, err := os.ReadFile("docs/modes.md")
	if err != nil {
		t.Fatal(err)
	}
	content := string(text)
	for _, required := range []string{
		"subcommand family for generating deployment",
		"artifacts and managing the state of a standard systemd installation",
		"sudo /usr/local/bin/click-dog deploy uninstall",
		"remove a standard systemd installation",
	} {
		if !strings.Contains(content, required) {
			t.Errorf("operation-modes deploy coverage missing %q", required)
		}
	}
}

func TestAnsibleInstallRecordsCreatedRuntimeIdentity(t *testing.T) {
	text, err := os.ReadFile("deploy/ansible/playbook.yaml")
	if err != nil {
		t.Fatal(err)
	}
	content := string(text)
	for _, required := range []string{
		"/var/lib/click-dog-installer",
		"installer-created-user",
		"installer-created-group",
		"click_dog_user_before.rc != 0",
		"click_dog_group_before.rc != 0",
		"click_dog_user_before.rc != 0 and click_dog_group_before.rc != 0",
		`mode: "0700"`,
		`mode: "0600"`,
	} {
		if !strings.Contains(content, required) {
			t.Errorf("Ansible playbook must record only identities it creates: missing %q", required)
		}
	}
}

// Brand attribution: the README carries the full sentence with the founder
// named; the landing footer carries the short form, and the landing's visible
// copy does not name the founder (the support page does, as creator and
// maintainer). The surfaces ship separately (README to the public repo,
// home.html to the site), so a brand URL or wording change in one must land
// in the others.
func TestReadmeAttribution_MatchesLanding(t *testing.T) {
	// README.md ships in the public archive, so it is checked before the
	// internal-only guard: the public repo's CI enforces its line too.
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	const wantReadme = "An open-source project from [Futureproof.dev](https://futureproof.dev/), created and maintained by [Colin Taylor](https://futureproof.dev/profile)."
	if !strings.Contains(string(readme), wantReadme) {
		t.Errorf("README.md is missing the attribution line %q", wantReadme)
	}
	if strings.Contains(string(readme), "a brand of Colt Consulting Ltd") {
		t.Error("README.md still carries the retired long attribution wording")
	}

	requireInternalSite(t)

	home, err := os.ReadFile("www/home.html")
	if err != nil {
		t.Fatal(err)
	}
	text := string(home)
	for _, want := range []string{
		`<p class="attribution">A <a href="https://futureproof.dev/">Futureproof.dev</a> project.</p>`,
		`<h2>Get help taking Click-Dog to production</h2>`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("www/home.html is missing %q", want)
		}
	}
	// The JSON-LD still names the founder for search engines; the page body
	// must not, so a person link can only come back deliberately.
	bodyAt := strings.Index(text, "<body>")
	if bodyAt < 0 {
		t.Fatal("www/home.html has no <body>")
	}
	body := text[bodyAt:]
	if strings.Contains(body, "Colin Taylor") || strings.Contains(body, `href="https://futureproof.dev/profile"`) {
		t.Error("www/home.html names the founder in its visible copy; the support page carries that")
	}
	if strings.Contains(text, "a brand of Colt Consulting Ltd") {
		t.Error("www/home.html still carries the retired long attribution wording")
	}
}

// TestPublicDocs_CommandsRunAsWritten pins rules for the commands an operator
// copies from the docs: code blocks, inline code, and <pre> and <code> in the
// site's HTML.
//
//   - Under sudo, click-dog is named by a path, because sudo's secure_path on
//     RHEL and its rebuilds leaves out /usr/local/bin, so a bare `click-dog`
//     is not found there; the docs use /usr/local/bin/click-dog.
//   - A click-dog command that passes a config under /etc/click-dog runs
//     through sudo, because that directory is private to the click-dog user.
//   - A click-dog command never passes --config click-dog.yaml. That is the
//     flag's default, which counts as no --config and reads
//     /etc/click-dog/click-dog.yaml first; the docs name ./click-dog.yaml.
//   - No command has a secret typed after NAME=, where shell history records
//     it; the docs read it with IFS= read -rs. That holds for a
//     here-document's lines too, which zsh keeps in history with their
//     command; they are input, so no other rule checks them.
//   - A silent read is IFS= read -rs NAME. Without IFS=, read drops blanks
//     at either end of the secret.
//   - No shell command passes a secret variable as an argument to a program
//     ($DD_API_KEY in curl's -H, say): ps shows a process's arguments to
//     every user on the host. Shell builtins such as printf start no
//     process, so the docs pipe the secret from printf.
//   - Nothing follows a silent read (read -s), or a command that can read
//     the terminal (terminalPrompt lists them: sudo, ssh, a --wizard, docker
//     compose exec, and others), in its shell code block. A shell without
//     bracketed paste (bash before 5.1, as on RHEL 8 and macOS) runs a pasted
//     block a line at a time, so read would take the next line as the
//     secret, and the secret typed after it would run as a command and land
//     in history; sudo asking for a password takes the next lines as its
//     answers the same way, and other prompts discard them. The docs chain
//     the commands onto that line with && \ (or ; \ where the next one
//     must run anyway), or give each its own block. A loop, if, case,
//     group, subshell or here-document counts as one command: the shell
//     reads it whole before it runs any of it, so a prompt inside one takes
//     the lines pasted after it, not the lines inside it.
//   - Every shell command closes in its code block. One the scan reads as
//     still open would swallow the rest of the block unchecked.
//
// In a shell code block the rules check each simple command, split as the
// shell splits them (simpleCommands) and reported at its own line; other
// text gets a looser split. The click-dog rules skip commands inside
// containers and shell wrappers such as `sh -c`. The changelog quotes the
// old forms, so it is skipped.
func TestPublicDocs_CommandsRunAsWritten(t *testing.T) {
	changelog := filepath.Join("docs", "changelog.md")
	clickDogCommands := 0
	for _, path := range publicDocFiles(t) {
		if path == changelog {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		commands, unclosed := docCommands(string(raw))
		if unclosed {
			t.Errorf("%s: a code fence is never closed, so the scan cannot tell commands from prose", path)
		}
		problems, found := docCommandProblems(commands)
		clickDogCommands += found
		for _, problem := range problems {
			t.Errorf("%s:%s", path, problem)
		}
	}
	// The docs hold a few hundred click-dog commands. A much lower count
	// means the scan stopped finding them, not that they went away.
	t.Logf("checked %d click-dog commands", clickDogCommands)
	if clickDogCommands < 200 {
		t.Fatalf("found only %d click-dog commands; the docs scan is not finding them", clickDogCommands)
	}
}

// docCommandProblems returns what breaks the rules
// TestPublicDocs_CommandsRunAsWritten pins in one file's commands, each as
// "LINE: problem", and how many of the commands run click-dog.
func docCommandProblems(commands []docCommand) (problems []string, clickDogCommands int) {
	report := func(line int, problem, text string) {
		problems = append(problems, fmt.Sprintf("%d: %s: %s", line, problem, text))
	}
	readBlock, promptBlock, prompter := 0, 0, ""
	for _, command := range commands {
		if command.hereDoc {
			// zsh keeps a here-document in history with its command.
			if problem := typedSecretProblem(command.text, true); problem != "" {
				report(command.line, problem, command.text)
			}
			continue
		}
		if command.unfinished {
			report(command.line, "the shell is still reading where this code block ends; an if, loop, case, group, subshell, substitution, quote or here-document never closes, or a backslash, &&, ||, | or |& has nothing after it. A block that is not shell input takes a fence language, such as text", command.text)
		}
		switch {
		case command.shell && command.block == readBlock:
			report(command.line, "follows a read in the same code block; pasted together, read takes this line as the secret. Chain it onto the read line with && \\", command.text)
		case command.shell && command.block == promptBlock:
			report(command.line, "follows "+prompter+" in the same code block; pasted together, it takes or discards this line, which never runs. Chain it onto that line with && \\, or give it its own block", command.text)
		}
		readsSecret, prompts := false, ""
		var simples []simpleCommand
		if command.shell {
			simples = simpleCommands(command.text)
		} else {
			// Text that is not shell input, such as inline code in prose or
			// a YAML value, gets a loose split that a stray apostrophe
			// cannot derail.
			for _, part := range shellCommandSeparator.Split(command.text, -1) {
				simples = append(simples, simpleCommand{text: strings.Trim(strings.TrimSpace(part), "(){} ")})
			}
		}
		for _, sc := range simples {
			simple, line := sc.text, command.lineOf(sc.offset)
			problem, runsClickDog := clickDogCommandProblem(simple)
			if runsClickDog {
				clickDogCommands++
			}
			if problem != "" {
				report(line, problem, simple)
			}
			if problem := typedSecretProblem(simple, command.shell); problem != "" {
				report(line, problem, simple)
			}
			tokens := strings.Fields(simple)
			if problem := silentReadProblem(tokens, command.shell); problem != "" {
				report(line, problem, simple)
			}
			if command.shell {
				if problem := secretArgumentProblem(tokens); problem != "" {
					report(line, problem, simple)
				}
			}
			readsSecret = readsSecret || readsSilently(tokens)
			if p := terminalPrompt(tokens); p != "" && prompts == "" {
				prompts = p
			}
		}
		if command.shell && readsSecret {
			readBlock = command.block
		}
		if command.shell && prompts != "" {
			promptBlock, prompter = command.block, prompts
		}
	}
	return problems, clickDogCommands
}

// TestUsageBanner_ExamplesFollowTheSudoRules holds `click-dog help` to the
// docs' sudo rules, and pins the config path its examples name: the
// ./click-dog.yaml that init writes, never `--config click-dog.yaml`, which
// is the flag's default and so tries /etc/click-dog/click-dog.yaml first.
func TestUsageBanner_ExamplesFollowTheSudoRules(t *testing.T) {
	banner := strings.Replace(usageBanner, "%s", "test", 1)
	if strings.Contains(banner, "/etc/click-dog/config.yaml") {
		t.Error("the help examples name /etc/click-dog/config.yaml; the installed config is /etc/click-dog/click-dog.yaml")
	}
	_, examples, found := strings.Cut(banner, "Examples")
	if !found {
		t.Fatal("the help text has no Examples section")
	}
	installed := false
	for _, line := range strings.Split(examples, "\n") {
		line = strings.TrimSpace(line)
		problem, _ := clickDogCommandProblem(line)
		if problem != "" {
			t.Errorf("help example %q: %s", line, problem)
		}
		if strings.HasPrefix(line, "sudo -u click-dog /usr/local/bin/click-dog ") && strings.Contains(line, "/etc/click-dog/click-dog.yaml") {
			installed = true
		}
	}
	if !installed {
		t.Error("the help examples show no command for an installed host")
	}
}

// TestClickDogCommandProblem_ClassifiesCommandForms pins the command forms the
// docs scan accepts and rejects, including the sudo option, env and prefix
// forms and the --config default.
func TestClickDogCommandProblem_ClassifiesCommandForms(t *testing.T) {
	for _, tc := range []struct {
		command string
		bad     bool
	}{
		{"sudo -u click-dog /usr/local/bin/click-dog check --config /etc/click-dog/click-dog.yaml", false},
		{"sudo /usr/local/bin/click-dog deploy uninstall --yes", false},
		{"sudo --preserve-env=HTTPS_PROXY /usr/local/bin/click-dog self-update", false},
		{"click-dog self-update --check", false},
		{"click-dog deploy status --json", false},
		{"click-dog test tls --collector otel-collector.internal:4317", false},
		{"DD_API_KEY=... DD_APP_KEY=... click-dog create-dashboards", false},
		{"docker compose exec click-dog click-dog check --config /etc/click-dog/click-dog.yaml", false},
		{"docker compose run --rm click-dog check --config /etc/click-dog/click-dog.yaml", false},
		{"kubectl exec -n click-dog deploy/click-dog -- click-dog check --config /etc/click-dog/click-dog.yaml", false},
		{"podman exec click-dog click-dog check --config /etc/click-dog/click-dog.yaml", false},
		{"sudo systemctl restart click-dog", false},
		{"sudo -u click-dog", false},
		{"sudo click-dog deploy uninstall", true},
		{"sudo -u click-dog click-dog check --config /etc/click-dog/click-dog.yaml", true},
		{"sudo -iu click-dog click-dog check", true},
		{"sudo --user=click-dog click-dog check", true},
		{"sudo --user click-dog click-dog check", true},
		{"sudo -E click-dog self-update", true},
		{"sudo --preserve-env=HTTPS_PROXY click-dog self-update", true},
		{"sudo env HTTPS_PROXY=http://proxy:3128 click-dog self-update", true},
		{"sudo -- click-dog self-update", true},
		{"$ sudo click-dog self-update", true},
		{"click-dog test tls --config /etc/click-dog/click-dog.yaml", true},
		{"/usr/local/bin/click-dog validate --config /etc/click-dog/click-dog.yaml", true},
		{"click-dog --dry-run --config /etc/click-dog/click-dog.yaml", true},
		{"click-dog check --config=/etc/click-dog/click-dog.yaml", true},
		{"click-dog check -config /etc/click-dog/other.yaml", true},
		{`click-dog check --config "/etc/click-dog/click-dog.yaml"`, true},
		{"/tmp/click-dog validate --config /etc/click-dog/click-dog.yaml", true},
		{"./click-dog validate --config /etc/click-dog/click-dog.yaml", true},
		{"sudo ./click-dog self-update", false},
		{"time click-dog check --config /etc/click-dog/click-dog.yaml", true},
		{"env FOO=1 click-dog check --config /etc/click-dog/click-dog.yaml", true},
		{"if ! click-dog validate --config /etc/click-dog/click-dog.yaml", true},
		{"sudo env -u HOME click-dog check", true},
		{"sudo timeout 30 click-dog check", true},
		{"sudo nice -n 10 click-dog check", true},
		{`sudo -u click-dog env PATH="$PATH" click-dog check`, true},
		{"click-dog check --config ./click-dog.yaml", false},
		{"click-dog init --output click-dog.yaml", false},
		{"click-dog validate --config other/click-dog.yaml", false},
		{"docker compose run --rm click-dog check --config click-dog.yaml", false},
		{"click-dog check --config click-dog.yaml", true},
		{"./click-dog --dry-run --config=click-dog.yaml", true},
		{`click-dog check -config "click-dog.yaml"`, true},
		{"./click-dog backfill --dry-run --config click-dog.yaml --start 2024-01-15T00:00:00Z", true},
		{"click-dog check --config ./x.yaml --config click-dog.yaml", true},
		{"click-dog check --config click-dog.yaml --config ./x.yaml", false},
		{"click-dog check --config ./x.yaml --config /etc/click-dog/click-dog.yaml", true},
	} {
		problem, _ := clickDogCommandProblem(tc.command)
		if got := problem != ""; got != tc.bad {
			t.Errorf("clickDogCommandProblem(%q) reported a problem = %v, want %v", tc.command, got, tc.bad)
		}
	}
}

// TestTypedSecretProblem_ClassifiesCommandForms pins where the docs scan finds
// a secret typed on the command line: a literal after export, declare -x or
// typeset -x, an assignment before a program, including after sudo and env,
// and docker's or podman's -e/--env NAME=VALUE in each spelling. Expanded and
// empty values pass, and so do names that only contain the word, such as
// CLICKHOUSE_PASSWORD_FILE. A bare assignment is typed in a code block but is
// prose quoting the form outside one.
func TestTypedSecretProblem_ClassifiesCommandForms(t *testing.T) {
	for _, tc := range []struct {
		command string
		fenced  bool
		bad     bool
	}{
		{"read -rs CLICKHOUSE_PASSWORD", false, false},
		{"export CLICKHOUSE_PASSWORD", false, false},
		{`CLICKHOUSE_PASSWORD="$password" clickhouse-client -q 'SELECT 1'`, false, false},
		{"CLICKHOUSE_PASSWORD= click-dog check --config ./click-dog.yaml", false, false},
		{"CLICKHOUSE_PASSWORD=...", false, false},
		{"CLICKHOUSE_PASSWORD=...", true, true},
		{"CLICKHOUSE_PASSWORD=", true, false},
		{"sudo env CLICKHOUSE_PASSWORD=...", false, false},
		{"HTTPS_PROXY=http://proxy:3128 click-dog self-update", false, false},
		{"CLICKHOUSE_PASSWORD_FILE=/run/secrets/ch click-dog check", false, false},
		{"docker run -e SPLUNK_HEC_TOKEN_FILE=/run/secrets/hec image", false, false},
		{"MAX_TOKENS=100 click-dog check", false, false},
		{"export PASSWORD_MIN_LENGTH=12", false, false},
		{"docker run -d -e HONEYCOMB_API_KEY -p 4317:4317 otel/opentelemetry-collector-contrib", false, false},
		{`sed -e 's/TOKEN=x/y/' file`, false, false},
		{`curl -H "DD-API-KEY: ${DD_API_KEY}" https://api.datadoghq.com`, false, false},
		{"export CLICKHOUSE_PASSWORD=...", false, true},
		{`export CLICKHOUSE_PASSWORD="..."`, false, true},
		{"export CLICKHOUSE_PASSWORD='...'", false, true},
		{"declare -x CLICKHOUSE_PASSWORD=x", false, true},
		{"typeset -x SPLUNK_HEC_TOKEN=x", false, true},
		{"DD_API_KEY=... DD_APP_KEY=... click-dog create-dashboards", false, true},
		{"sudo CLICKHOUSE_PASSWORD=secret bash /tmp/install.sh install --systemd", false, true},
		{"sudo env CLICKHOUSE_PASSWORD=secret bash /tmp/install.sh install", false, true},
		{"$ SPLUNK_HEC_TOKEN=abc click-dog test export", false, true},
		{"docker run -d -e HONEYCOMB_API_KEY=... -p 4317:4317 otel/opentelemetry-collector-contrib", false, true},
		{"docker run -eHONEYCOMB_API_KEY=x image", false, true},
		{"docker run -e=HONEYCOMB_API_KEY=x image", false, true},
		{"podman run --env=SPLUNK_HEC_TOKEN=abc image", false, true},
		{"docker run --env KEEPER_PASSWORD=x image", false, true},
		{`export "CLICKHOUSE_PASSWORD=x"`, false, true},
		{`docker run -e "SPLUNK_HEC_TOKEN=x" image`, false, true},
		{"clickhouse-client --password lit -q 'SELECT 1'", false, true},
		{"clickhouse-client --password=lit", false, true},
		{"kubectl create secret generic ch --from-literal=password=lit", false, true},
		{"clickhouse-client --password --multiquery", false, false},
		{`clickhouse-client --password "$PW"`, false, false},
		{"clickhouse-client --password < /tmp/q.sql", false, false},
		{"kubectl create secret generic ch --from-literal=user=bob", false, false},
		{"CLICKHOUSE_PASSWORD=change-me", false, false},
	} {
		if got := typedSecretProblem(tc.command, tc.fenced) != ""; got != tc.bad {
			t.Errorf("typedSecretProblem(%q, fenced=%v) reported a problem = %v, want %v", tc.command, tc.fenced, got, tc.bad)
		}
	}
}

// TestReadsSilently_ClassifiesReads pins which reads the docs scan treats as
// waiting at the terminal for a secret.
func TestReadsSilently_ClassifiesReads(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{"read -rs CLICKHOUSE_PASSWORD", true},
		{"read -s -r DD_API_KEY", true},
		{"IFS= read -rs CLICKHOUSE_PASSWORD", true},
		{"builtin read -rs X", true},
		{"{ read -rs X", true},
		{"while read -r line", false},
		{"read -r line", false},
		{"read X", false},
		{"echo read -rs", false},
		{`read -p "Password: " -rs X`, true},
		{"read -r -s X", true},
	} {
		if got := readsSilently(strings.Fields(tc.command)); got != tc.want {
			t.Errorf("readsSilently(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}

// TestSilentReadProblem_RequiresEmptyIFS pins that a silent read keeps blanks
// at either end of the secret, and that prose naming `read -rs` passes.
func TestSilentReadProblem_RequiresEmptyIFS(t *testing.T) {
	for _, tc := range []struct {
		command string
		shell   bool
		bad     bool
	}{
		{"IFS= read -rs CLICKHOUSE_PASSWORD", true, false},
		{"IFS='' read -rs X", true, false},
		{`IFS="" read -rs X`, false, false},
		{"$ IFS= read -rs X", true, false},
		{"read -rs CLICKHOUSE_PASSWORD", true, true},
		{"read -rs CLICKHOUSE_PASSWORD", false, true},
		{"IFS=: read -rs X", true, true},
		{"read -rs", true, true},
		{"read -rs", false, false},
		{"read -r line", true, false},
	} {
		if got := silentReadProblem(strings.Fields(tc.command), tc.shell) != ""; got != tc.bad {
			t.Errorf("silentReadProblem(%q, shell=%v) reported a problem = %v, want %v", tc.command, tc.shell, got, tc.bad)
		}
	}
}

// TestSecretArgumentProblem_ClassifiesCommands pins which commands put a
// secret where ps shows it: a program's arguments, not a builtin's, an
// assignment, or a variable named for a file.
func TestSecretArgumentProblem_ClassifiesCommands(t *testing.T) {
	for _, tc := range []struct {
		command string
		bad     bool
	}{
		{`curl -H "DD-API-KEY: ${DD_API_KEY}" https://api.datadoghq.com`, true},
		{`sudo curl -H "DD-APPLICATION-KEY: $DD_APP_KEY" x`, true},
		{`clickhouse-client --password "$CLICKHOUSE_PASSWORD"`, true},
		{`docker run -e "HONEYCOMB_API_KEY=$HONEYCOMB_API_KEY" img`, true},
		{`printf 'DD-API-KEY: %s\n' "$DD_API_KEY"`, false},
		{`echo "$CLICKHOUSE_PASSWORD"`, false},
		{`export DD_API_KEY DD_APP_KEY`, false},
		{`CLICKHOUSE_PASSWORD="$CLICKHOUSE_PASSWORD" clickhouse-client -q 'SELECT 1'`, false},
		{`docker run -e HONEYCOMB_API_KEY img`, false},
		{`sudo --preserve-env=CLICKHOUSE_PASSWORD bash install.sh`, false},
		{`click-dog check --config "$CLICKHOUSE_PASSWORD_FILE"`, false},
		{`curl -H @- -d "@dashboards/${dashboard}" https://api.datadoghq.com`, false},
		{`sudo printf '%s' "$DD_API_KEY"`, true},
		{`env printf '%s' "$DD_API_KEY"`, true},
		{`nohup echo "$CLICKHOUSE_PASSWORD"`, true},
		{`/usr/bin/printf '%s' "$DD_API_KEY"`, true},
		{`sudo CLICKHOUSE_PASSWORD="$CLICKHOUSE_PASSWORD" bash install.sh`, true},
		{`command printf '%s' "$DD_API_KEY"`, false},
		{`env CLICKHOUSE_PASSWORD="$CLICKHOUSE_PASSWORD" bash install.sh`, true},
	} {
		if got := secretArgumentProblem(strings.Fields(tc.command)) != ""; got != tc.bad {
			t.Errorf("secretArgumentProblem(%q) reported a problem = %v, want %v", tc.command, got, tc.bad)
		}
	}
}

// TestTerminalPrompt_NamesCommandsThatPrompt pins which commands the docs scan
// treats as prompting at the terminal, so that a pasted line after one in the
// same block would become its answer.
func TestTerminalPrompt_NamesCommandsThatPrompt(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    string
	}{
		{"sudo systemctl restart click-dog", "a sudo command"},
		{"curl -fsSL https://example.com/install.sh", ""},
		{"scp click-dog.yaml HOST:/tmp/", "scp"},
		{"ssh -t HOST", "ssh"},
		{"click-dog init --wizard -o click-dog.yaml", "a --wizard"},
		{"./click-dog analyze trace --config ./click-dog.yaml --wizard", "a --wizard"},
		{"click-dog init --profile production -o /tmp/new.yaml", "click-dog init's short prompt"},
		{"click-dog init --ch-host ch.internal -o click-dog.yaml", ""},
		{"click-dog init --collector=otel:4317", ""},
		{"click-dog validate --config ./click-dog.yaml", ""},
		{"click-dog analyze trace --wizard=true", "a --wizard"},
		{"rsync -a dist/ HOST:/tmp/", "rsync"},
		{"ansible-vault create secrets.yaml", "ansible-vault"},
		{"ansible-playbook site.yml --ask-vault-pass", "ansible-playbook's password prompt"},
		{"ansible-playbook site.yml --vault-password-file pw", ""},
		{"clickhouse-client --host ch -u admin --password", "clickhouse-client's password prompt"},
		{"clickhouse-client --password --multiquery", "clickhouse-client's password prompt"},
		{`clickhouse-client --password "$PW"`, ""},
		{"docker compose exec click-dog click-dog check", "docker compose exec"},
		{"docker compose exec -T click-dog click-dog check", "docker compose exec"},
		{"docker compose exec --interactive=false click-dog click-dog check", ""},
		{"docker compose run --rm click-dog check", "docker compose run"},
		{"docker-compose exec click-dog sh", "docker-compose exec"},
		{"docker exec -it click-dog sh", "docker exec -i"},
		{"docker exec click-dog ls", ""},
		{"docker run --rm -i img", "docker run -i"},
		{"kubectl exec -it pod -- sh", "kubectl exec -i"},
		{"kubectl logs pod", ""},
		{"click-dog create-dashboards --dashboard query", "click-dog create-dashboards, which can ask about an existing dashboard"},
		{"click-dog create-dashboards --on-exists overwrite", ""},
		{"click-dog deploy docker -o out", "click-dog deploy docker, which can ask for the ClickHouse password"},
		{"click-dog deploy kubernetes --update -o out", ""},
	} {
		if got := terminalPrompt(strings.Fields(tc.command)); got != tc.want {
			t.Errorf("terminalPrompt(%q) = %q, want %q", tc.command, got, tc.want)
		}
	}
}

// TestDocs_ChainedStepsRunWhenTheyShould pins how chained docs steps behave
// when one fails, which the docs scan cannot see: it checks only that the
// lines are joined. A rollback starts the service again even when the copy
// fails; both smoke tests run even when the first fails; an editor's exit
// status gates nothing; and the log-group step runs again cleanly.
func TestDocs_ChainedStepsRunWhenTheyShould(t *testing.T) {
	requireInternalDocs(t)
	smoke := "test export --config /etc/click-dog/click-dog.yaml; sudo -u click-dog /usr/local/bin/click-dog test tracing"
	for _, tc := range []struct {
		path, find, want string
		exact            bool
	}{
		{"docs/updating.md", "click-dog.prev /usr/local/bin/click-dog;", "/usr/local/bin/click-dog; sudo systemctl start click-dog && click-dog version", false},
		{"docs/install.md", "test export", smoke, false},
		{"docs/integrations/generic-otlp.md", "test export", smoke, false},
		{"docs/integrations/honeycomb.md", "test export", smoke, false},
		{"docs/install.md", "sudo vi ", "sudo vi /etc/click-dog/click-dog.yaml", true},
		{"docs/docker.md", "groupadd", "{ getent group 65532 >/dev/null || sudo groupadd -g 65532 click-dog-logs; } && sudo usermod -aG 65532 filebeat", false},
	} {
		raw, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		commands, _ := docCommands(string(raw))
		found := false
		for _, command := range commands {
			if !command.shell || !strings.Contains(command.text, tc.find) {
				continue
			}
			found = true
			if tc.exact && command.text != tc.want || !tc.exact && !strings.Contains(command.text, tc.want) {
				t.Errorf("%s:%d: want %q, got %q", tc.path, command.line, tc.want, command.text)
			}
		}
		if !found {
			t.Errorf("%s: no shell command contains %q", tc.path, tc.find)
		}
	}
}

// TestConfigExample_CommandsRunAsWritten holds the shell commands in
// config.yaml.example's comments to the docs' secret rules: nothing typed
// after NAME=, and a read shares its line with the command that needs it.
func TestConfigExample_CommandsRunAsWritten(t *testing.T) {
	raw, err := os.ReadFile("config.yaml.example")
	if err != nil {
		t.Fatalf("read config.yaml.example: %v", err)
	}
	reads := 0
	for n, line := range strings.Split(string(raw), "\n") {
		comment, isComment := strings.CutPrefix(strings.TrimSpace(line), "#")
		if !isComment {
			continue
		}
		comment = strings.TrimSpace(comment)
		for _, simple := range shellCommandSeparator.Split(comment, -1) {
			if problem := typedSecretProblem(strings.TrimSpace(simple), false); problem != "" {
				t.Errorf("config.yaml.example:%d: %s: %s", n+1, problem, comment)
			}
			if problem := silentReadProblem(strings.Fields(simple), false); problem != "" {
				t.Errorf("config.yaml.example:%d: %s: %s", n+1, problem, comment)
			}
		}
		if strings.HasPrefix(comment, "IFS= read -rs ") {
			reads++
			if !strings.Contains(comment, "&& ./click-dog ") {
				t.Errorf("config.yaml.example:%d: the read is not on the line that runs click-dog: %s", n+1, comment)
			}
		}
	}
	if reads == 0 {
		t.Error("config.yaml.example shows no IFS= read -rs for the password")
	}
}

// TestDocCommands_FindsCopyableCommands pins where the docs scan finds
// commands and the line it reports for each: fenced lines with backslash
// continuations joined and comments dropped, a loop or subshell read whole,
// inline code wrapped across lines but not across paragraphs, and HTML <pre>
// lines and <code>.
func TestDocCommands_FindsCopyableCommands(t *testing.T) {
	text := "Intro with `sudo click-dog\ndeploy uninstall` wrapped.\n" + // line 1
		"\n" + // line 3
		"```bash\n" + // line 4
		"docker compose logs click-dog\n" + // line 5
		"click-dog check \\\r\n" + // line 6
		"  --config /etc/click-dog/click-dog.yaml  # trailing comment\n" + // line 7
		"# a comment ending in a backslash \\\n" + // line 8
		"sudo click-dog self-update\n" + // line 9
		"```\n" + // line 10
		"Site: <code>sudo click-dog &amp;&amp; true</code>\n" + // line 11
		"<pre class=\"code\">\n" + // line 12
		"click-dog deploy status\n" + // line 13
		"sudo click-dog check</pre>\n" + // line 14
		"A stray ` here.\n" + // line 15
		"\n" + // line 16
		"And ` there.\n" + // line 17
		"<pre class=\"code\">\n" + // line 18
		"<span class=\"key\">clickhouse</span>:\n" + // line 19
		"  password: ${CLICKHOUSE_PASSWORD}</pre>\n" + // line 20
		"```bash\n" + // line 21
		"sudo true &&\n" + // line 22
		"  echo ok |\n" + // line 23
		"  cat\n" + // line 24
		"```\n" + // line 25
		"```yaml\n" + // line 26
		"script: |\n" + // line 27
		"  click-dog check\n" + // line 28
		"```\n" + // line 29
		"```bash\n" + // line 30
		"sudo true &&\n" + // line 31
		"  # a comment\n" + // line 32
		"\n" + // line 33
		"  echo ok\n" + // line 34
		"```\n" + // line 35
		"```bash\n" + // line 36
		"for host in a b; do\n" + // line 37
		"  ssh \"$host\" true\n" + // line 38
		"done\n" + // line 39
		"(\n" + // line 40
		"  cd /tmp\n" + // line 41
		"  ls\n" + // line 42
		")\n" + // line 43
		"case \"$1\" in\n" + // line 44
		"  start) sudo true ;;\n" + // line 45
		"  *)\n" + // line 46
		"    echo other ;;\n" + // line 47
		"esac\n" + // line 48
		"```\n" // line 49
	want := []docCommand{
		{line: 5, text: "docker compose logs click-dog", block: 1, shell: true},
		{line: 6, text: "click-dog check --config /etc/click-dog/click-dog.yaml", block: 1, shell: true},
		{line: 9, text: "sudo click-dog self-update", block: 1, shell: true},
		{line: 22, text: "sudo true && echo ok | cat", block: 2, shell: true},
		{line: 27, text: "script: |", block: 3},
		{line: 28, text: "click-dog check", block: 3},
		{line: 31, text: "sudo true && echo ok", block: 4, shell: true},
		{line: 37, text: `for host in a b; do ssh "$host" true; done`, block: 5, shell: true},
		{line: 40, text: "( cd /tmp; ls; )", block: 5, shell: true},
		{line: 44, text: `case "$1" in start) sudo true ;; *) echo other ;; esac`, block: 5, shell: true},
		{line: 13, text: "click-dog deploy status", block: 6, shell: true},
		{line: 14, text: "sudo click-dog check", block: 6, shell: true},
		{line: 19, text: "clickhouse:", block: 7},
		{line: 20, text: "password: ${CLICKHOUSE_PASSWORD}", block: 7},
		{line: 1, text: "sudo click-dog deploy uninstall"},
		{line: 11, text: "sudo click-dog && true"},
	}
	got, unclosed := docCommands(text)
	if unclosed {
		t.Fatal("docCommands reported an unclosed fence in a closed one")
	}
	if len(got) != len(want) {
		t.Fatalf("docCommands found %d commands, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		// lineStarts is pinned through docCommandProblems' line numbers.
		got[i].lineStarts = nil
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("command %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if _, unclosed := docCommands("```bash\nsudo click-dog check\n"); !unclosed {
		t.Error("docCommands did not report an unclosed fence")
	}
}

// TestDocCommandProblems_ReadsCompoundsWhole pins that the docs scan reads a
// loop, if, case, group, subshell, function, quote or here-document as the
// one command the shell reads before it runs any of it, so a prompt inside
// one cannot take its later lines, and that it still checks each simple
// command inside.
func TestDocCommandProblems_ReadsCompoundsWhole(t *testing.T) {
	fence := func(lines ...string) string { return "```bash\n" + strings.Join(lines, "\n") + "\n```\n" }
	for _, test := range []struct {
		name string
		text string
		// want holds the start of each problem: its line, then its words.
		want []string
	}{
		{"prompt inside a loop", fence(`for host in a b; do`, `  ssh "$host" true`, `done`), nil},
		{"line after a loop that prompts", fence(`for host in a b; do`, `  ssh "$host" true`, `done`, `echo next`),
			[]string{"5: follows ssh"}},
		{"prompt inside an until loop", fence(`until curl -fsS http://localhost:8080/readyz; do`, `  sudo journalctl -u click-dog -n 5`, `  sleep 2`, `done`), nil},
		{"prompt inside a subshell", fence(`(`, `  set -e`, `  sudo true`, `)`), nil},
		{"line after a subshell that prompts", fence(`(`, `  sudo true 2>&1`, `)`, `echo next`),
			[]string{"5: follows a sudo command"}},
		{"line after an if that reads a secret", fence(`if true; then`, `  IFS= read -rs CLICKHOUSE_PASSWORD`, `fi`, `echo next`),
			[]string{"5: follows a read"}},
		{"case with patterns", fence(`case "$(uname -s)" in`, `  Linux) sudo true ;;`, `  Darwin|FreeBSD) ssh host true ;;`, `  *) echo other ;;`, `esac`), nil},
		{"case with reserved words as patterns", fence(`case "$1" in`, `  if) echo if ;;`, `  done|for) echo loop ;;`, `  (fi) echo fi ;;`, `esac`, `sudo true`), nil},
		{"case on a bare substitution", fence(`case $(uname -s) in`, `  (Linux) sudo true ;;`, `  *) echo other`, `esac`), nil},
		{"function", fence(`check() {`, `  sudo true`, `}`), nil},
		{"function keyword", fence(`function check {`, `  sudo true`, `}`), nil},
		{"group with a redirection", fence(`{`, `  sudo true`, `} > out.txt`), nil},
		{"here-document after sudo", fence(`sudo tee /etc/click-dog/extra.yaml <<'EOF'`, `clickhouse:`, `  host: ch1`, `EOF`), nil},
		{"line after a here-document", fence(`sudo tee /etc/click-dog/extra.yaml <<'EOF'`, `clickhouse:`, `EOF`, `echo next`),
			[]string{"5: follows a sudo command"}},
		{"here-document with tabs", fence("cat <<-EOF", "\tbody", "\tEOF", `sudo true`), nil},
		{"quote across lines", fence(`echo 'first`, `sudo click-dog check'`, `sudo true`), nil},
		{"keywords as arguments", fence(`for x in a; do`, `  echo $(date) done`, `  echo "fi" '}'`, `  sudo true`, `done`), nil},
		{"quoted reserved word", fence(`for x in a; do`, `  "done" || true`, `  sudo true`, `done`), nil},
		{"escaped quote", fence(`echo "say \"hi\""`, `sudo true`), nil},
		{"here-string", fence(`grep -q x <<< "$out"`, `sudo true`), nil},
		{"escaped parentheses", fence(`find . \( -name '*.log' \) -print`, `sudo true`), nil},
		{"line after a case item that prompts", fence(`case "$(uname -s)" in`, `  Linux) sudo systemctl restart click-dog ;;`, `esac`, `echo next`),
			[]string{"5: follows a sudo command"}},
		{"case item checked", fence(`case "$(uname -s)" in`, `  Linux) sudo click-dog check ;;`, `esac`),
			[]string{"3: sudo runs a bare click-dog"}},
		{"line after a quoted #", fence(`sudo sed -i 's/^  # tls_enabled:/  tls_enabled:/' /etc/click-dog/click-dog.yaml`, `echo next`),
			[]string{"3: follows a sudo command"}},
		{"comment after ;", fence(`true;# it's fine`, `sudo true`), nil},
		{"line ending in an argument named in", fence(`for host in ch1 ch2; do`, `  echo restarting in`, `  ssh "$host" true`, `done`, `echo next`),
			[]string{"6: follows ssh"}},
		{"line after a substitution that prompts", fence(`KEY="$(cat key)" VALUE=$(sudo cat /etc/click-dog/value)`, `echo next`),
			[]string{"3: follows a sudo command"}},
		{"secret typed in a here-document", fence(`cat > dd.conf <<'EOF'`, `DD_API_KEY=abc123`, `EOF`),
			[]string{"3: DD_API_KEY is typed"}},
		{"here-document in an indented fence", "1. Write it:\n\n   ```bash\n   cat <<EOF\n   body\n   EOF\n   sudo true\n   ```\n", nil},
		{"here-document with a redirection after it", fence(`cat <<EOF>out`, `body`, `EOF`, `sudo true`), nil},
		{"shift in arithmetic", fence(`echo $((1 << 20)) $(( (2 + 3) * 4 ))`, `(( count++ ))`, `sudo true`), nil},
		{"pipe of both streams", fence(`sudo true |&`, `  tee log`), nil},
		{"ANSI-C quote", fence(`echo $'it\'s'`, `sudo true`), nil},
		{"backquotes", fence("echo `date +%s` \"it's\"", `sudo true`), nil},
		{"line after sudo in a pre block", "<pre>sudo true\necho next</pre>\n",
			[]string{"2: follows a sudo command"}},
		{"loop in a pre block", "<pre>for host in a b; do\n  ssh \"$host\" true\ndone</pre>\n", nil},
		{"&& with nothing after it", fence(`sudo true &&`),
			[]string{"2: the shell is still reading"}},
		{"backslash with nothing after it", fence(`sudo true \`),
			[]string{"2: the shell is still reading"}},
		{"here-document after a backslash", fence(`sudo tee /etc/click-dog/extra.yaml >/dev/null <<'EOF' && \`, `  sudo click-dog check`, `clickhouse:`, `EOF`, `sudo systemctl restart click-dog`, `echo next`),
			[]string{"3: sudo runs a bare click-dog", "6: follows a sudo command", "7: follows a sudo command"}},
		{"line after a quoted substitution that prompts", fence(`OUT="$(cd /etc/click-dog && sudo cat token)"`, `echo next`),
			[]string{"3: follows a sudo command"}},
		{"line after quoted backquotes that prompt", fence("OUT=\"`cd /etc/click-dog && sudo cat token`\"", `echo next`),
			[]string{"3: follows a sudo command"}},
		{"quotes inside a quoted substitution", fence(`echo "Found: $(grep -c "can't" log)"`, `sudo systemctl restart click-dog`, `click-dog check  # don't skip this`),
			[]string{"4: follows a sudo command"}},
		{"subshell in a quoted substitution", fence(`echo "$( (cd /tmp && ls) )"`, `sudo true`), nil},
		{"array assignments", fence(`cmd=(sudo systemctl status click-dog)`, `args=(click-dog check --config /etc/click-dog/click-dog.yaml)`, `"${cmd[@]}"`), nil},
		{"problem inside a subshell at its own line", fence(`(`, `  cd /tmp`, `  export DD_API_KEY=abc123`, `)`),
			[]string{"4: export types DD_API_KEY"}},
		{"inline code with an apostrophe", "Run `echo it's; sudo click-dog check` now.\n",
			[]string{"1: sudo runs a bare click-dog"}},
		{"# right after a backquote", fence("echo `hostname`#1; sudo true", `echo next`),
			[]string{"3: follows a sudo command"}},
		{"# right after a substitution", fence(`echo $(hostname)#1; sudo click-dog check`),
			[]string{"2: sudo runs a bare click-dog"}},
		{"substitution as a case pattern", fence(`case "$1" in`, `  "$(hostname)") sudo systemctl restart click-dog ;;`, `esac`, `echo next`),
			[]string{"5: follows a sudo command"}},
		{"backquotes as a case pattern", fence(`case "$1" in`, "  `(hostname)`) sudo systemctl restart click-dog ;;", `esac`, `echo next`),
			[]string{"5: follows a sudo command"}},
		{"array across lines", fence(`cmd=(`, `  sudo click-dog check`, `  if done`, `)`, `"${cmd[@]}"`), nil},
		{"substitution checked once", fence(`OUT="$( sudo click-dog check )"`),
			[]string{"2: sudo runs a bare click-dog"}},
		{"escaped trailing blank", fence(`for x in a; do`, "  echo a\\ ", `  sudo click-dog check`, `done`),
			[]string{"4: sudo runs a bare click-dog"}},
		{"loop that never closes", fence(`for x in a; do`, `  echo "$x"`),
			[]string{"2: the shell is still reading"}},
		{"quote that never closes", fence(`echo 'oops`),
			[]string{"2: the shell is still reading"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			commands, unclosed := docCommands(test.text)
			if unclosed {
				t.Fatal("docCommands reported an unclosed fence")
			}
			problems, _ := docCommandProblems(commands)
			if len(problems) != len(test.want) {
				t.Fatalf("problems = %q, want %d starting %q\ncommands: %+v", problems, len(test.want), test.want, commands)
			}
			for i, want := range test.want {
				if !strings.HasPrefix(problems[i], want) {
					t.Errorf("problem %d = %q, want it to start %q", i, problems[i], want)
				}
			}
		})
	}
}

// TestSimpleCommands_SplitsAsTheShellDoes pins how the docs scan splits one
// command into the simple commands its rules check: at operators outside
// quotes and substitutions, without reserved words, headers or patterns.
func TestSimpleCommands_SplitsAsTheShellDoes(t *testing.T) {
	for _, test := range []struct {
		text string
		want []string
	}{
		{`sudo click-dog check 2>&1 | tee check.log`, []string{"sudo click-dog check 2>&1", "tee check.log"}},
		{`awk '$2 == "x" { print; n++ }' sums.txt && echo ok`, []string{`awk '$2 == "x" { print; n++ }' sums.txt`, "echo ok"}},
		{"echo `date; uname` done", []string{"date", "uname", "echo `…` done"}},
		{`OUT="$(cd /etc/click-dog && sudo cat token)" click-dog check`, []string{"cd /etc/click-dog", "sudo cat token", `OUT="$(…)" click-dog check`}},
		{`echo "Found: $(grep -c "can't" log)"`, []string{`grep -c "can't" log`, `echo "Found: $(…)"`}},
		{`for f in $(ls /etc/click-dog); do sudo cat "$f"; done`, []string{"ls /etc/click-dog", `sudo cat "$f"`}},
		{`cmd=(sudo systemctl status click-dog) && "${cmd[@]}"`, []string{"cmd=(…)", `"${cmd[@]}"`}},
		{`diff <(sort a) <(sort b)`, []string{"sort a", "sort b", "diff <(…) <(…)"}},
		{`echo $((1 << 20)) # a shift`, []string{"echo $((1 << 20))"}},
		{`for host in a b; do ssh "$host" true; done`, []string{`ssh "$host" true`}},
		{`if ! sudo -n true; then echo no; fi`, []string{"sudo -n true", "echo no"}},
		{`case "$1" in start) sudo true ;; *) echo other ;; esac`, []string{"sudo true", "echo other"}},
		{`KEY=$(sudo cat key) click-dog check`, []string{"sudo cat key", "KEY=$(…) click-dog check"}},
		{`{ getent group 65532 >/dev/null || sudo groupadd -g 65532 click-dog-logs; } && sudo usermod -aG 65532 filebeat`,
			[]string{"getent group 65532 >/dev/null", "sudo groupadd -g 65532 click-dog-logs", "sudo usermod -aG 65532 filebeat"}},
		{`(cd /tmp && ls)`, []string{"cd /tmp", "ls"}},
		{`echo "$x" $(date)`, []string{"date", `echo "$x" $(…)`}},
	} {
		var got []string
		for _, command := range simpleCommands(test.text) {
			if before, _, _ := strings.Cut(command.text, "…"); !strings.HasPrefix(test.text[command.offset:], before) {
				t.Errorf("simpleCommands(%q): %q is not at offset %d", test.text, command.text, command.offset)
			}
			got = append(got, command.text)
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("simpleCommands(%q) = %q, want %q", test.text, got, test.want)
		}
	}
}

type lineStart struct{ offset, line int }

// lineOf returns the line that the byte at offset in c's text came from.
func (c docCommand) lineOf(offset int) int {
	line := c.line
	for _, start := range c.lineStarts {
		if start.offset <= offset {
			line = start.line
		}
	}
	return line
}

type docCommand struct {
	line int
	text string
	// block numbers the fenced code blocks and HTML <pre> blocks of a file
	// from 1; 0 is a command outside them.
	block int
	// shell reports a block whose every line is typed into a shell: a fence
	// with no language or a shell one (bash, sh, shell, console, zsh), or an
	// HTML <pre> that does not open with a YAML key.
	shell bool
	// unfinished reports a shell command still open where its block ends: a
	// compound command, group, subshell, substitution, quote or
	// here-document that never closes, or a backslash, &&, ||, | or |& with
	// nothing after it.
	unfinished bool
	// lineStarts maps offsets in a shell command's text to the lines they
	// came from, for a command read across lines.
	lineStarts []lineStart
	// hereDoc marks a line of a here-document: input to the command before
	// it, not a command.
	hereDoc bool
}

// shellFenceLanguages are the fence languages whose lines are shell input.
var shellFenceLanguages = map[string]bool{"": true, "bash": true, "sh": true, "shell": true, "console": true, "zsh": true}

var (
	docFence = regexp.MustCompile("^\\s*(```|~~~)\\s*([A-Za-z0-9_+-]*)")
	// A code span ends at its paragraph: it never crosses a blank line.
	docInlineCode         = regexp.MustCompile("`((?:[^`\\n]|\\n[^`\\n])+)`")
	docHTMLPre            = regexp.MustCompile(`(?s)<pre[^>]*>(.*?)</pre>`)
	docHTMLCode           = regexp.MustCompile(`(?s)<code[^>]*>(.*?)</code>`)
	docHTMLTag            = regexp.MustCompile(`<[^>]+>`)
	docYAMLKey            = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*:(\s|$)`)
	shellCommandSeparator = regexp.MustCompile(`&&|\|\||;|\||&`)
	shellAssignment       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	shellTrailingComment  = regexp.MustCompile(`\s#.*$`)
)

// docCommands returns the commands a reader can copy from text: the commands
// of each fenced code block (blockCommands), then of each HTML <pre>, then
// each inline code span and HTML <code> element. unclosed reports a fence
// that never closes, which would turn the rest of the page inside out.
func docCommands(text string) (commands []docCommand, unclosed bool) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	prose := make([]string, len(lines))
	block := 0
	for i := 0; i < len(lines); i++ {
		fence := docFence.FindStringSubmatch(lines[i])
		if fence == nil {
			prose[i] = lines[i]
			continue
		}
		// Markdown strips the opening fence's indentation, as when a list
		// item holds the block, from each line of the block.
		indent := len(lines[i]) - len(strings.TrimLeft(lines[i], " \t"))
		start := i + 1
		for i++; i < len(lines) && !docFence.MatchString(lines[i]); i++ {
		}
		unclosed = i == len(lines)
		body := make([]string, 0, i-start)
		for _, line := range lines[start:i] {
			cut := 0
			for cut < indent && cut < len(line) && (line[cut] == ' ' || line[cut] == '\t') {
				cut++
			}
			body = append(body, line[cut:])
		}
		block++
		commands = append(commands, blockCommands(body, start+1, block, shellFenceLanguages[strings.ToLower(fence[2])])...)
	}

	outside := strings.Join(prose, "\n")
	lineOf := func(offset int) int { return strings.Count(outside[:offset], "\n") + 1 }
	for _, loc := range docHTMLPre.FindAllStringSubmatchIndex(outside, -1) {
		block++
		var body []string
		for _, line := range strings.Split(outside[loc[2]:loc[3]], "\n") {
			body = append(body, html.UnescapeString(docHTMLTag.ReplaceAllString(line, "")))
		}
		// A <pre> that opens with a YAML key, such as the homepage's config
		// tabs, is a file to save, not lines for a shell.
		shell := true
		for _, line := range body {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				shell = !docYAMLKey.MatchString(line)
				break
			}
		}
		commands = append(commands, blockCommands(body, lineOf(loc[2]), block, shell)...)
	}
	// Blank the <pre> blocks, keeping their newlines, so their <code> is not
	// scanned a second time and later line numbers still hold.
	outside = docHTMLPre.ReplaceAllStringFunc(outside, func(block string) string {
		return strings.Repeat("\n", strings.Count(block, "\n"))
	})
	for _, loc := range docInlineCode.FindAllStringSubmatchIndex(outside, -1) {
		span := strings.Join(strings.Fields(outside[loc[2]:loc[3]]), " ")
		commands = append(commands, docCommand{line: lineOf(loc[0]), text: span})
	}
	for _, loc := range docHTMLCode.FindAllStringSubmatchIndex(outside, -1) {
		inner := html.UnescapeString(docHTMLTag.ReplaceAllString(outside[loc[2]:loc[3]], ""))
		commands = append(commands, docCommand{line: lineOf(loc[0]), text: strings.Join(strings.Fields(inner), " ")})
	}
	return commands, unclosed
}

// blockCommands returns the commands in one code block's lines, the first of
// them on line first of the file. Outside a shell block each line is a
// command, past backslash continuations, with any # comment dropped. In a
// shell block the lines join as the shell reads them (shellReader): past a
// backslash or a line that ends in &&, ||, | or |&, and until every compound
// command, group, subshell, substitution, quote and here-document closes. A
// here-document's lines follow its command, each marked hereDoc.
func blockCommands(lines []string, first, block int, shell bool) (commands []docCommand) {
	if !shell {
		for k := 0; k < len(lines); k++ {
			start, line := k, fencedLine(lines[k])
			for strings.HasSuffix(line, "\\") && k+1 < len(lines) {
				k++
				line = strings.TrimSuffix(line, "\\") + " " + fencedLine(lines[k])
			}
			if text := strings.Join(strings.Fields(line), " "); text != "" {
				commands = append(commands, docCommand{line: first + start, text: text, block: block})
			}
		}
		return commands
	}
	var reader shellReader
	start, joined := 0, ""
	var starts []lineStart
	var input []docCommand
	finish := func(unfinished bool) {
		commands = append(commands, docCommand{
			line: first + start, text: joined, block: block, shell: true,
			unfinished: unfinished, lineStarts: starts,
		})
		commands = append(commands, input...)
		joined, starts, input = "", nil, nil
	}
	for k, line := range lines {
		// A here-document starts on the line after the one that names it,
		// once that line has ended: not after a backslash, nor inside a
		// quote.
		if reader.inHereDoc() && !reader.backslash && !reader.inQuote() {
			if !reader.hereDocLine(line) {
				input = append(input, docCommand{line: first + k, text: strings.TrimSpace(line), block: block, hereDoc: true})
			}
		} else {
			glue := reader.glue()
			if code := strings.Join(strings.Fields(reader.read(line)), " "); code != "" {
				if joined == "" {
					start, joined = k, code
					starts = []lineStart{{offset: 0, line: first + k}}
				} else {
					if strings.HasSuffix(joined, "\\") {
						// Keep the blank that backslash escaped, so it does
						// not escape the glue instead.
						joined += " "
					}
					joined += glue
					starts = append(starts, lineStart{offset: len(joined), line: first + k})
					joined += code
				}
			}
		}
		if joined != "" && !reader.pending() {
			finish(false)
		}
	}
	if joined != "" {
		finish(true)
	}
	return commands
}

// fencedLine returns one line of a code block that is not shell, with any
// comment removed and trailing blanks trimmed, so a continuation backslash
// is its last character and a comment line ending in one does not swallow
// the next line.
func fencedLine(line string) string {
	line = strings.TrimRight(line, " \t\r")
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return ""
	}
	return strings.TrimRight(shellTrailingComment.ReplaceAllString(line, ""), " \t")
}

// simpleCommand is one simple command from simpleCommands: its text, and
// where it starts in the text it came from.
type simpleCommand struct {
	text   string
	offset int
}

// simpleCommands returns the simple commands in one command's text, the way
// the shell splits them: at operators outside quotes, without the reserved
// words around them (if, then, do, done, { and the like), a for, select or
// case header, or a case pattern, and without a # comment. The command in a
// $( ), backquote or <( ) substitution, quoted or not, comes back on its
// own, before the command whose word holds it, which shows it as $(…).
func simpleCommands(text string) (commands []simpleCommand) {
	reader := shellReader{emit: func(command string, offset int) {
		commands = append(commands, simpleCommand{text: command, offset: offset})
	}}
	reader.read(text)
	return commands
}

// shellReader follows what the lines of a shell code block open: if, for,
// while, until, select and case compounds, { } groups, ( ) subshells, $( ),
// <( ) and backquote substitutions, (( )) arithmetic, array assignments,
// quotes, and here-documents. The shell reads each of them whole before it
// runs any of it, so a command inside a loop that prompts cannot take the
// loop's later lines; it takes the lines pasted after the loop, which arrive
// while the loop runs.
type shellReader struct {
	stack    []string     // unclosed openers, innermost last: if, loop, case, {, (, $(, `, ((, $((, array
	frames   []shellFrame // the quotes and substitutions the last line ended inside (shellTokens)
	hereDocs []hereDoc
	command  bool   // the next word is in command position
	header   bool   // the words of a for, select or case header come next
	headers  []bool // header outside each substitution in progress, innermost last
	caseIn   bool   // a case waits for the in before its first pattern
	pattern  bool   // in a case, a pattern comes next
	// patternDepth counts the parentheses a substitution in a case pattern
	// has open, and patternTick a backquote there, whose ) is not the
	// pattern's.
	patternDepth int
	patternTick  bool
	arrayFrom    int  // where the elements of the array in progress start
	backslash    bool // the last line ended in a backslash continuation
	needsMore    bool // the last line ended in &&, ||, | or |&
	openEnd      bool // the last line ended where a command can follow on the same line
	// emit, when set, receives each simple command's text and offset, which
	// spans collects as byte ranges of line.
	emit  func(command string, offset int)
	spans []shellSpan
	line  string
}

type hereDoc struct {
	word string
	tabs bool // <<- strips leading tabs before matching the delimiter
}

// shellSpan is the byte range of a simple command in progress; start is -1
// before its first word. from is where a substitution's command text
// starts, and cuts are the substitutions and array elements inside the
// range, which its text shows as … so the rules do not read their words as
// the command's.
type shellSpan struct {
	start, end int
	from       int
	cuts       []shellSpan
}

func (r *shellReader) open() bool {
	return len(r.stack) > 0 || len(r.frames) > 0 || len(r.hereDocs) > 0
}

// pending reports whether the shell reads another line before it runs what
// it has read.
func (r *shellReader) pending() bool { return r.open() || r.backslash || r.needsMore }

func (r *shellReader) inHereDoc() bool { return len(r.hereDocs) > 0 }

// inQuote reports whether the last line ended inside a quote, where a
// newline is part of a word.
func (r *shellReader) inQuote() bool {
	n := len(r.frames)
	return n > 0 && strings.IndexByte(`'"$`, r.frames[n-1].kind) >= 0
}

// glue returns what joins the next line to the command text before it: a
// space where the newline falls inside a word, a quote or an array's
// elements, or where a command can follow on the same line (after an operator, do, then, { and
// the like), and otherwise ;, since a newline ends a simple command.
func (r *shellReader) glue() string {
	if r.backslash || r.inQuote() || r.openEnd || r.top() == "array" {
		return " "
	}
	return "; "
}

// hereDocLine reads one line of the here-document in progress and reports
// whether it was the delimiter that ends it.
func (r *shellReader) hereDocLine(line string) bool {
	doc := r.hereDocs[0]
	line = strings.TrimRight(line, "\r")
	if doc.tabs {
		line = strings.TrimLeft(line, "\t")
	}
	if line != doc.word {
		return false
	}
	r.hereDocs = r.hereDocs[1:]
	return true
}

func (r *shellReader) top() string {
	if len(r.stack) == 0 {
		return ""
	}
	return r.stack[len(r.stack)-1]
}

func (r *shellReader) push(opener string) { r.stack = append(r.stack, opener) }

func (r *shellReader) pop() { r.stack = r.stack[:len(r.stack)-1] }

// close pops opener if it is the innermost. A closer that matches nothing
// is left alone rather than closing something else.
func (r *shellReader) close(opener string) {
	if r.top() == opener {
		r.pop()
	}
}

func (r *shellReader) arithmetic() bool {
	for _, opener := range r.stack {
		if strings.HasPrefix(opener, "((") || strings.HasPrefix(opener, "$((") {
			return true
		}
	}
	return false
}

// read follows one line and returns its text without its # comment or a
// continuation backslash, trimmed.
func (r *shellReader) read(line string) string {
	line = strings.TrimRight(line, "\r")
	tokens, frames, codeEnd, backslash := shellTokens(line, r.frames)
	code := strings.TrimRight(line[:codeEnd], " \t")
	if backslash {
		code = strings.TrimRight(strings.TrimSuffix(code, "\\"), " \t")
	}
	if !r.backslash && !r.inQuote() && r.top() != "array" {
		// A newline ends a simple command, as ; does.
		r.command, r.header = true, false
	}
	r.frames, r.backslash, r.line = frames, backslash, line
	if r.emit != nil {
		r.spans = []shellSpan{{start: -1}}
	}
	for k := 0; k < len(tokens); k++ {
		k = r.token(tokens, k)
	}
	if len(tokens) > 0 {
		last := tokens[len(tokens)-1]
		r.needsMore = last.op && (last.text == "&&" || last.text == "||" || last.text == "|" || last.text == "|&")
	}
	for r.emit != nil && len(r.spans) > 0 {
		r.flush()
		r.spans = r.spans[:len(r.spans)-1]
	}
	return code
}

// token follows tokens[k] and returns the index of the last token it used.
func (r *shellReader) token(tokens []shellToken, k int) int {
	t := tokens[k]
	reserved := !t.op && !t.quoted
	r.openEnd = false
	switch {
	case r.arithmetic():
		r.arithmeticToken(t)
		return k
	case r.pattern && r.top() == "case":
		// Only a pattern's ) or the closing esac matter here: ( and |
		// inside a pattern open nothing, but a substitution in the pattern
		// keeps its own parentheses and backquotes.
		switch {
		case r.patternTick:
			r.patternTick = !t.op || t.text != "`"
		case t.op && t.text == "`":
			r.patternTick = true
		case t.op && (t.text == "$(" || t.text == "<(" || t.text == ">("):
			r.patternDepth++
		case t.op && t.text == "$((":
			r.patternDepth += 2
		case t.op && (t.text == "(" || t.text == "((") && r.patternDepth > 0:
			r.patternDepth += len(t.text)
		case t.op && t.text == ")" && r.patternDepth > 0:
			r.patternDepth--
		case reserved && t.text == "esac" && r.patternDepth == 0:
			r.pop()
			r.pattern, r.command = false, false
		case t.op && t.text == ")":
			r.pattern, r.command, r.openEnd = false, true, true
		}
		return k
	case r.caseIn && r.top() == "case" && reserved && t.text == "in":
		r.caseIn, r.header, r.pattern, r.openEnd = false, false, true, true
		return k
	case t.op:
		return r.operator(tokens, k)
	case !r.command:
		if !r.header {
			r.addWord(t)
		}
		return k
	}
	if reserved {
		switch t.text {
		case "if":
			r.push("if")
			r.openEnd = true
			return k
		case "while", "until":
			r.push("loop")
			r.openEnd = true
			return k
		case "for", "select":
			r.push("loop")
			r.command, r.header = false, true
			return k
		case "case":
			r.push("case")
			r.caseIn, r.command, r.header = true, false, true
			return k
		case "{":
			r.flush()
			r.push("{")
			r.openEnd = true
			return k
		case "}", "fi", "done", "esac":
			r.close(map[string]string{"}": "{", "fi": "if", "done": "loop", "esac": "case"}[t.text])
			r.command = false
			return k
		case "then", "do", "else", "elif", "!", "time":
			r.openEnd = true
			return k
		case "function":
			// The name follows; its { or () comes after in command position.
			if k+1 < len(tokens) && !tokens[k+1].op {
				k++
			}
			return k
		}
	}
	// The first word of a simple command, an assignment too, ends command
	// position: a reserved word after it is an ordinary word.
	r.addWord(t)
	r.command = false
	return k
}

// operator follows the operator tokens[k] and returns the index of the last
// token it used.
func (r *shellReader) operator(tokens []shellToken, k int) int {
	t := tokens[k]
	switch t.text {
	case "(", "((":
		r.flush()
		r.push(t.text)
		r.command, r.openEnd = true, true
	case "$(", "<(", ">(", "$((", "`":
		if t.text == "`" && r.top() == "`" {
			r.closeSubstitution(t)
			return k
		}
		// The substitution is part of the word around it, unless that word
		// is in a header; its command is one of its own.
		if !r.header {
			r.addWord(t)
		}
		switch t.text {
		case "$((":
			r.push("$((")
		case "`":
			r.push("`")
		default:
			r.push("$(")
		}
		if t.text != "$((" {
			r.headers = append(r.headers, r.header)
			r.header = false
			if r.emit != nil {
				r.spans = append(r.spans, shellSpan{start: -1, from: t.end})
			}
		}
		r.command, r.openEnd = true, true
	case "a(":
		// An array assignment's elements are words, not commands.
		r.addWord(t)
		r.push("array")
		r.arrayFrom, r.command = t.end, false
	case ")":
		switch r.top() {
		case "(":
			r.pop()
			r.flush()
		case "$(":
			r.closeSubstitution(t)
			return k
		case "array":
			r.pop()
			r.addWord(t)
			if r.emit != nil {
				span := &r.spans[len(r.spans)-1]
				span.cuts = append(span.cuts, shellSpan{start: r.arrayFrom, end: t.start})
			}
			r.command = false
			return k
		}
		r.command = true
	case "<<", "<<-":
		r.addWord(t)
		if k+1 < len(tokens) && !tokens[k+1].op {
			k++
			r.addWord(tokens[k])
			r.hereDocs = append(r.hereDocs, hereDoc{word: tokens[k].text, tabs: t.text == "<<-"})
		}
	case "<", ">", ">>", "<&", ">&", "&>", "&>>", "<>", ">|", "<<<":
		// A redirection and its target leave command position as it was.
		r.addWord(t)
		if k+1 < len(tokens) && !tokens[k+1].op {
			k++
			r.addWord(tokens[k])
		}
	case ";;", ";&", ";;&":
		r.flush()
		r.pattern = r.top() == "case"
		r.command, r.header, r.openEnd = true, false, true
	default: // ; & && || | |&
		r.flush()
		r.command, r.header, r.openEnd = true, false, true
	}
	return k
}

// closeSubstitution ends the $( ), <( ) or backquote substitution in
// progress at its closing token t: its command goes to emit, and the word
// around it goes on.
func (r *shellReader) closeSubstitution(t shellToken) {
	r.pop()
	from := -1
	if r.emit != nil && len(r.spans) > 1 {
		from = r.spans[len(r.spans)-1].from
		r.flush()
		r.spans = r.spans[:len(r.spans)-1]
	}
	if n := len(r.headers); n > 0 {
		r.header, r.headers = r.headers[n-1], r.headers[:n-1]
	}
	if !r.header {
		r.addWord(t)
		if from >= 0 {
			span := &r.spans[len(r.spans)-1]
			span.cuts = append(span.cuts, shellSpan{start: from, end: t.start})
		}
	}
	r.command = false
}

// arithmeticToken follows one token inside (( )) or $(( )), where << is a
// shift and nothing opens but parentheses. Its closing )) arrives as two ).
func (r *shellReader) arithmeticToken(t shellToken) {
	if !t.op {
		return
	}
	switch t.text {
	case "(", "((", "$(", "$((", "<(", ">(":
		r.push("(")
	case ")":
		switch top := r.top(); top {
		case "((", "$((":
			r.stack[len(r.stack)-1] = top + ")"
		case "(()", "$(()":
			r.pop()
			if !r.header {
				r.addWord(t)
			}
			r.command = top == "(()"
		default:
			r.pop()
		}
	}
}

func (r *shellReader) addWord(t shellToken) {
	if r.emit == nil {
		return
	}
	span := &r.spans[len(r.spans)-1]
	if span.start < 0 {
		span.start = t.start
	}
	span.end = t.end
}

// flush sends the simple command in progress to emit.
func (r *shellReader) flush() {
	if r.emit == nil {
		return
	}
	span := &r.spans[len(r.spans)-1]
	if span.start >= 0 {
		var text strings.Builder
		at := span.start
		for _, cut := range span.cuts {
			if cut.start >= at && cut.end <= span.end {
				text.WriteString(r.line[at:cut.start] + "…")
				at = cut.end
			}
		}
		text.WriteString(r.line[at:span.end])
		r.emit(text.String(), span.start)
	}
	span.start, span.cuts = -1, nil
}

// shellToken is a word or an operator from shellTokens.
type shellToken struct {
	text       string // a word's text with its quotes removed
	start, end int    // its bytes in the line
	op         bool
	// quoted reports a word with any quoting or escape in it, which is
	// never a reserved word.
	quoted bool
}

// shellFrame is a quote or a substitution that a line of shell input can
// end inside.
type shellFrame struct {
	// kind is ' for '…', $ for $'…', " for "…", ( for a $( ), <( ), $(( ))
	// or array ( ), and ` for a backquote command.
	kind  byte
	depth int // inside (: the parentheses opened in it and not yet closed
}

// shellOperators are the operators shellTokens splits out, longest first:
// control operators, redirections, and the openers of substitutions and
// arithmetic.
var shellOperators = []string{
	"$((", "&>>", "<<<", "<<-", ";;&",
	"$(", "<(", ">(", "((", "&&", "||", "|&", ";;", ";&", "<<", ">>", "<&", ">&", "&>", "<>", ">|",
	";", "&", "|", "(", ")", "<", ">",
}

// shellArrayAssignment matches the word before the ( of an array
// assignment, NAME=( … ) or NAME+=( … ).
var shellArrayAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=$`)

// shellTokens splits one line of shell input into words and operators, the
// way the shell's grammar sees them, and stops at a # that starts a word,
// which starts a comment. A substitution inside double quotes comes out as
// tokens too, so its command can be read. open holds the quotes and
// substitutions the line before ended inside, and frames the ones this line
// ends inside. codeEnd is where a comment starts, and backslash reports a
// line that ends in a continuation backslash.
func shellTokens(line string, open []shellFrame) (tokens []shellToken, frames []shellFrame, codeEnd int, backslash bool) {
	frames = append([]shellFrame(nil), open...)
	var word strings.Builder
	start, inWord, quoted := 0, false, false
	// glued is the index just after a closing ) or backquote of a
	// substitution, where the word around it goes on: a # there is part of
	// the word, not a comment.
	glued := -1
	// char adds the byte at i, or what it escapes, to the word in progress.
	char := func(i int, c byte, quote bool) {
		if !inWord {
			start, inWord = i, true
		}
		quoted = quoted || quote
		if c != 0 {
			word.WriteByte(c)
		}
	}
	flush := func(end int) {
		if inWord {
			tokens = append(tokens, shellToken{text: word.String(), start: start, end: end, quoted: quoted})
		}
		word.Reset()
		inWord, quoted = false, false
	}
	operator := func(text string, i, size int) {
		flush(i)
		tokens = append(tokens, shellToken{text: text, op: true, start: i, end: i + size})
	}
	top := func() byte {
		if len(frames) == 0 {
			return 0
		}
		return frames[len(frames)-1].kind
	}
	push := func(kind byte, depth int) { frames = append(frames, shellFrame{kind: kind, depth: depth}) }
	pop := func() { frames = frames[:len(frames)-1] }
	for i := 0; i < len(line); {
		ch := line[i]
		switch top() {
		case '\'', '$':
			switch {
			case ch == '\'':
				char(i, 0, true)
				pop()
				i++
			case ch == '\\' && top() == '$':
				if i+1 == len(line) {
					flush(len(line))
					return tokens, frames, len(line), true
				}
				char(i, line[i+1], true)
				i += 2
			default:
				char(i, ch, true)
				i++
			}
			continue
		case '"':
			switch {
			case ch == '"':
				char(i, 0, true)
				pop()
				i++
			case ch == '\\':
				if i+1 == len(line) {
					flush(len(line))
					return tokens, frames, len(line), true
				}
				char(i, line[i+1], true)
				i += 2
			case strings.HasPrefix(line[i:], "$(("):
				operator("$((", i, 3)
				push('(', 1)
				i += 3
			case strings.HasPrefix(line[i:], "$("):
				operator("$(", i, 2)
				push('(', 0)
				i += 2
			case ch == '`':
				operator("`", i, 1)
				push('`', 0)
				i++
			default:
				char(i, ch, true)
				i++
			}
			continue
		}
		// A command: the line itself, or one inside a substitution.
		switch {
		case ch == ' ' || ch == '\t':
			flush(i)
			i++
		case ch == '#' && !inWord && i != glued:
			return tokens, frames, i, false
		case ch == '\\':
			if i+1 == len(line) {
				flush(i)
				return tokens, frames, len(line), true
			}
			char(i, line[i+1], true)
			i += 2
		case ch == '\'' || ch == '"':
			char(i, 0, true)
			push(ch, 0)
			i++
		case ch == '$' && i+1 < len(line) && (line[i+1] == '\'' || line[i+1] == '"'):
			char(i, 0, true)
			if line[i+1] == '\'' {
				push('$', 0)
			} else {
				push('"', 0)
			}
			i += 2
		case ch == '`':
			operator("`", i, 1)
			if top() == '`' {
				pop()
				glued = i + 1
			} else {
				push('`', 0)
			}
			i++
		default:
			op := ""
			for _, candidate := range shellOperators {
				if strings.HasPrefix(line[i:], candidate) {
					op = candidate
					break
				}
			}
			if op == "" {
				char(i, ch, false)
				i++
				continue
			}
			text := op
			if op == "(" && inWord && !quoted && shellArrayAssignment.MatchString(word.String()) {
				text = "a("
			}
			operator(text, i, len(op))
			i += len(op)
			switch {
			case text == "a(" || op == "$(" || op == "<(" || op == ">(":
				push('(', 0)
			case op == "$((":
				push('(', 1)
			case top() == '(' && (op == "(" || op == "(("):
				frames[len(frames)-1].depth += len(op)
			case top() == '(' && op == ")":
				if frames[len(frames)-1].depth == 0 {
					pop()
					glued = i
				} else {
					frames[len(frames)-1].depth--
				}
			}
		}
	}
	flush(len(line))
	return tokens, frames, len(line), false
}

// clickDogCommandProblem returns what is wrong with one simple shell command
// under the click-dog rules TestPublicDocs_CommandsRunAsWritten pins, or "",
// and whether the command runs click-dog at all. Only a command whose
// program is click-dog, by name or by a path ending in /click-dog, is
// checked: container tools run the image's own binary as the image's user,
// and wrappers such as `sh -c '…'` hide their command from this parse.
func clickDogCommandProblem(command string) (problem string, runsClickDog bool) {
	const installed = "/usr/local/bin/click-dog"
	tokens := strings.Fields(command)
	i, viaSudo := programIndex(tokens)
	if i >= len(tokens) {
		return "", false
	}
	program := strings.Trim(tokens[i], `"'`)
	if program != "click-dog" && !strings.HasSuffix(program, "/click-dog") {
		return "", false
	}
	if viaSudo && program == "click-dog" {
		return "sudo runs a bare click-dog; name " + installed, true
	}
	if !viaSudo && passesEtcConfig(tokens[i+1:]) {
		return "passes a config under /etc/click-dog without sudo; run it as sudo -u click-dog " + installed, true
	}
	if value, ok := configArg(tokens[i+1:]); ok && value == config.DefaultConfigFlag {
		return "passes --config " + config.DefaultConfigFlag + ", which counts as no --config and reads " +
			config.DefaultConfigPath + " first; name ./" + config.DefaultConfigFlag, true
	}
	return "", true
}

// programIndex returns the index of the program one simple command runs,
// past a leading "$" prompt, assignments, the prefix words
// skipCommandPrefixes knows, and one sudo with its options, and whether sudo
// runs it. It returns len(tokens) when no program follows.
func programIndex(tokens []string) (i int, viaSudo bool) {
	if i < len(tokens) && tokens[i] == "$" {
		i++
	}
	for {
		next := skipCommandPrefixes(tokens, i)
		if next < len(tokens) && tokens[next] == "sudo" && !viaSudo {
			viaSudo = true
			next = skipSudoOptions(tokens, next+1)
		}
		if next == i {
			return i, viaSudo
		}
		i = next
	}
}

// secretVariable matches the names of environment variables that hold a
// password, token or key. The name must end in the word, so
// CLICKHOUSE_PASSWORD_FILE, which holds a path, and MAX_TOKENS do not match.
var secretVariable = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|TOKEN|SECRET|API_KEY|APP_KEY)$`)

// typedSecretProblem returns what is wrong when one simple shell command has
// a secret typed on the command line, or "": a literal value for a secret
// variable after export, declare -x or typeset -x, as an assignment before
// the program, or in docker's or podman's -e/--env NAME=VALUE. Shell history
// records each. A value that expands a variable and an empty value pass. A
// bare assignment with no program after it is typed too in a code block
// (fenced), but outside one it is prose quoting the form.
func typedSecretProblem(command string, fenced bool) string {
	tokens := strings.Fields(command)
	typed := func(assignment string) (string, bool) {
		assignment = strings.Trim(assignment, `"'`)
		if !shellAssignment.MatchString(assignment) {
			return "", false
		}
		name, value, _ := strings.Cut(assignment, "=")
		value = strings.Trim(value, `"'`)
		return name, secretVariable.MatchString(name) && value != "" && !strings.HasPrefix(value, "$")
	}
	const fix = "; read it with IFS= read -rs NAME && export NAME, so shell history never records it"
	i, _ := programIndex(tokens)
	if i >= len(tokens) && !fenced {
		return ""
	}
	for _, token := range tokens[:i] {
		if name, bad := typed(token); bad {
			return name + " is typed on the command line" + fix
		}
	}
	if i >= len(tokens) {
		return ""
	}
	args := tokens[i+1:]
	switch programName(tokens) {
	case "export", "declare", "typeset":
		for _, arg := range args {
			if name, bad := typed(arg); bad {
				return tokens[i] + " types " + name + fix
			}
		}
	case "docker", "podman":
		for j, arg := range args {
			var value string
			switch {
			case (arg == "-e" || arg == "--env") && j+1 < len(args):
				value = args[j+1]
			case strings.HasPrefix(arg, "--env="):
				value = strings.TrimPrefix(arg, "--env=")
			case strings.HasPrefix(arg, "-e") && !strings.HasPrefix(arg, "--"):
				value = strings.TrimPrefix(strings.TrimPrefix(arg, "-e"), "=")
			}
			if name, bad := typed(value); bad {
				return "-e types " + name + "; pass -e " + name + " to take it from the environment, and read it with IFS= read -rs"
			}
		}
	}
	for j, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--password="); ok && literalSecret(value) {
			return "--password= types the password; a bare --password prompts for it"
		}
		if arg == "--password" && j+1 < len(args) && literalSecret(args[j+1]) {
			return "--password types the password; a bare --password prompts for it"
		}
		if value, ok := strings.CutPrefix(arg, "--from-literal="); ok {
			if key, secret, _ := strings.Cut(value, "="); secretKey.MatchString(key) && literalSecret(secret) {
				return "--from-literal types " + key + "; use --from-file with a file written by IFS= read -rs"
			}
		}
	}
	return ""
}

// secretKey matches a key that holds a secret in KEY=VALUE arguments such as
// kubectl's --from-literal.
var secretKey = regexp.MustCompile(`(?i)(password|passwd|token|secret|key)$`)

// literalSecret reports whether a flag value is typed in full: not empty,
// not a variable, and not the next option or a redirect.
func literalSecret(value string) bool {
	value = strings.Trim(value, `"'`)
	return value != "" && strings.IndexByte("$-<>", value[0]) < 0
}

// readsSilently reports whether one simple command is a read with -s, which
// waits at the terminal for a secret. A read without -s, as in
// `… | while read -r line`, reads a pipe, not pasted lines.
func readsSilently(tokens []string) bool {
	i, _ := programIndex(tokens)
	if i >= len(tokens) || filepath.Base(tokens[i]) != "read" {
		return false
	}
	for _, arg := range tokens[i+1:] {
		// -p takes the prompt, so -s can come after it: read -p "…" -rs X.
		if readOptions.MatchString(arg) && strings.Contains(arg, "s") {
			return true
		}
	}
	return false
}

// readOptions matches a cluster of read's short options, such as -rs.
var readOptions = regexp.MustCompile(`^-[A-Za-z]+$`)

// silentReadProblem returns what is wrong when one simple command is a
// silent read without IFS=, or "". read drops blanks at either end of what it
// reads unless IFS is empty. Outside a shell block, a bare `read -rs` with no
// variable is prose naming the command, so only a read that names one is
// checked there.
func silentReadProblem(tokens []string, shell bool) string {
	if !readsSilently(tokens) {
		return ""
	}
	i, _ := programIndex(tokens)
	named := false
	for _, arg := range tokens[i+1:] {
		if !strings.HasPrefix(arg, "-") {
			named = true
			break
		}
	}
	if !shell && !named {
		return ""
	}
	for _, token := range tokens[:i] {
		if v, ok := strings.CutPrefix(token, "IFS="); ok && strings.Trim(v, `"'`) == "" {
			return ""
		}
	}
	return "read without IFS= drops blanks at either end of the secret; write IFS= read -rs NAME"
}

// shellBuiltins are the commands bash and zsh run without starting a
// process, so their arguments never show in ps.
var shellBuiltins = map[string]bool{
	"printf": true, "echo": true, "export": true, "read": true, "test": true, "[": true, "[[": true,
	"local": true, "declare": true, "typeset": true, "set": true, "unset": true, ":": true,
}

// startsProcess reports whether a prefix word before a builtin's name makes
// it run as a program: env, nohup, nice and timeout start one, and exec
// replaces the shell with one. A path, such as /usr/bin/printf, does the
// same, which shellBuiltins misses by name.
func startsProcess(prefix []string) bool {
	for _, token := range prefix {
		switch token {
		case "env", "nohup", "nice", "timeout", "exec":
			return true
		}
	}
	return false
}

// terminalPrompt names what in one simple command can read the terminal, and
// so take or discard the lines pasted after it, or returns "":
//   - sudo asking for a password;
//   - ssh, scp, sftp and rsync asking to trust a host or for a password, and
//     ansible-vault, ansible-playbook's --ask-* options and a bare
//     clickhouse-client --password asking for one;
//   - docker compose exec and run, which forward the terminal's input by
//     default, and docker exec or run and kubectl exec with -i;
//   - a --wizard;
//   - click-dog init's short prompt, which runs unless --ch-host,
//     --collector or --service gives a value; create-dashboards asking about
//     an existing dashboard unless --on-exists says; and deploy docker or
//     kubernetes asking for the ClickHouse password unless --update.
func terminalPrompt(tokens []string) string {
	i, viaSudo := programIndex(tokens)
	if viaSudo {
		return "a sudo command"
	}
	if i >= len(tokens) {
		return ""
	}
	name, args := programName(tokens), tokens[i+1:]
	has := func(flags ...string) bool {
		for _, arg := range args {
			flag, _, _ := strings.Cut(arg, "=")
			for _, f := range flags {
				if flag == f {
					return true
				}
			}
		}
		return false
	}
	interactive := func() bool {
		for _, arg := range args {
			if arg == "--interactive" || arg == "--stdin" || shortInteractive.MatchString(arg) {
				return true
			}
		}
		return false
	}
	sub := func(words ...string) bool {
		if len(args) < len(words) {
			return false
		}
		for k, w := range words {
			if args[k] != w {
				return false
			}
		}
		return true
	}
	switch {
	case name == "ssh" || name == "scp" || name == "sftp" || name == "rsync" || name == "ansible-vault":
		return name
	case name == "ansible-playbook" && has("--ask-vault-pass", "--ask-vault-password", "-J", "--ask-become-pass", "-K", "--ask-pass", "-k"):
		return "ansible-playbook's password prompt"
	case name == "clickhouse-client" && barePassword(args):
		return "clickhouse-client's password prompt"
	case name == "docker" && (sub("compose", "exec") || sub("compose", "run")) && !composeInputOff(args[2:]):
		return "docker compose " + args[1]
	case name == "docker-compose" && (sub("exec") || sub("run")) && !composeInputOff(args[1:]):
		return "docker-compose " + args[0]
	case (name == "docker" && (sub("exec") || sub("run")) || name == "kubectl" && sub("exec")) && interactive():
		return name + " " + args[0] + " -i"
	case has("--wizard", "-wizard"):
		return "a --wizard"
	case name == "click-dog" && sub("init") && !has("--ch-host", "-ch-host", "--collector", "-collector", "--service", "-service"):
		return "click-dog init's short prompt"
	case name == "click-dog" && sub("create-dashboards") && !has("--on-exists", "-on-exists"):
		return "click-dog create-dashboards, which can ask about an existing dashboard"
	case name == "click-dog" && (sub("deploy", "docker") || sub("deploy", "kubernetes")) && !has("--update", "-update"):
		return "click-dog " + args[0] + " " + args[1] + ", which can ask for the ClickHouse password"
	}
	return ""
}

// shortInteractive matches a cluster of short options with -i in it, such as
// docker's -it.
var shortInteractive = regexp.MustCompile(`^-[A-Za-z]*i[A-Za-z]*$`)

// composeInputOff reports whether docker compose exec or run arguments turn
// off its forwarding of the terminal's input, which -T alone does not.
func composeInputOff(args []string) bool {
	for _, arg := range args {
		if arg == "--interactive=false" || arg == "-i=false" {
			return true
		}
	}
	return false
}

// barePassword reports whether clickhouse-client's arguments hold a
// --password with no value after it, which prompts.
func barePassword(args []string) bool {
	for j, arg := range args {
		if arg == "--password" && (j+1 == len(args) || strings.IndexByte("-<|", args[j+1][0]) >= 0) {
			return true
		}
	}
	return false
}

// secretExpansion matches $NAME or ${NAME} in an argument, capturing NAME.
var secretExpansion = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)

// secretArgumentProblem returns what is wrong when one simple command passes
// a secret variable in a program's arguments, or "". ps shows a process's
// arguments to every user on the host. A shell builtin starts no process, and
// an assignment before the program sets its environment, which ps does not
// show to other users.
func secretArgumentProblem(tokens []string) string {
	i, viaSudo := programIndex(tokens)
	if i >= len(tokens) {
		return ""
	}
	args := tokens[i+1:]
	for j, token := range tokens[:i] {
		if token == "sudo" || token == "env" {
			// sudo and env are processes too: everything after either,
			// assignments included, is in its arguments.
			args = tokens[j+1:]
			break
		}
	}
	if !viaSudo && shellBuiltins[tokens[i]] && !startsProcess(tokens[:i]) {
		return ""
	}
	for _, arg := range args {
		for _, m := range secretExpansion.FindAllStringSubmatch(arg, -1) {
			if secretVariable.MatchString(m[1]) {
				return programName(tokens) + " gets $" + m[1] + " in its arguments, which ps shows to every user on the host; " +
					"pipe it from printf, a shell builtin (curl reads headers with -H @-)"
			}
		}
	}
	return ""
}

// programName returns the base name of the program one simple command runs,
// or "" when none follows its assignments and prefix words.
func programName(tokens []string) string {
	i, _ := programIndex(tokens)
	if i >= len(tokens) {
		return ""
	}
	return filepath.Base(strings.Trim(tokens[i], `"'`))
}

// skipCommandPrefixes returns the index of the first token after variable
// assignments and the words that run the next command themselves: env with
// its options and assignments, time, exec, nohup, command, nice -n N,
// timeout DURATION, and the shell keywords that can start a command.
func skipCommandPrefixes(tokens []string, i int) int {
	withArg := map[string]map[string]bool{
		"env":     {"-u": true, "--unset": true, "-C": true, "--chdir": true, "-S": true, "--split-string": true},
		"nice":    {"-n": true, "--adjustment": true},
		"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
	}
	for i < len(tokens) {
		token := tokens[i]
		switch {
		case shellAssignment.MatchString(token):
			i++
		case token == "!" || token == "if" || token == "then" || token == "else" || token == "elif" ||
			token == "do" || token == "while" || token == "until" || token == "time" ||
			token == "exec" || token == "nohup" || token == "command" || token == "builtin" || token == "{":
			i++
		case withArg[token] != nil:
			options := withArg[token]
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				if options[tokens[i]] {
					i++
				}
				i++
			}
			if token == "timeout" && i < len(tokens) {
				i++ // the duration
			}
		default:
			return i
		}
	}
	return i
}

// skipSudoOptions returns the index of the first token after sudo's options,
// skipping the argument of each option that takes one (-u click-dog, -iu
// click-dog, --user click-dog).
func skipSudoOptions(tokens []string, i int) int {
	longWithArg := map[string]bool{
		"--chdir": true, "--chroot": true, "--close-from": true, "--command-timeout": true,
		"--group": true, "--host": true, "--other-user": true, "--prompt": true,
		"--role": true, "--type": true, "--user": true,
	}
	for i < len(tokens) {
		token := tokens[i]
		switch {
		case token == "--":
			return i + 1
		case strings.HasPrefix(token, "--"):
			i++
			if !strings.Contains(token, "=") && longWithArg[token] {
				i++
			}
		case strings.HasPrefix(token, "-") && len(token) > 1:
			i++
			for k := 1; k < len(token); k++ {
				if strings.IndexByte("CDgpRrTtUu", token[k]) >= 0 {
					if k == len(token)-1 {
						i++
					}
					break
				}
			}
		default:
			return i
		}
	}
	return i
}

// passesEtcConfig reports whether args name a config under /etc/click-dog.
func passesEtcConfig(args []string) bool {
	value, ok := configArg(args)
	return ok && strings.HasPrefix(value, "/etc/click-dog/")
}

// configArg returns the config path args name, as `--config PATH`,
// `--config=PATH`, or the single-dash forms, with quotes removed. Given more
// than once, the last wins, as in Go's flag package.
func configArg(args []string) (path string, found bool) {
	for j, arg := range args {
		name, value, hasValue := strings.Cut(arg, "=")
		if name != "--config" && name != "-config" {
			continue
		}
		if !hasValue && j+1 < len(args) {
			value = args[j+1]
		}
		path, found = strings.Trim(value, `"'`), true
	}
	return path, found
}
