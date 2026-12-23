package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/coltconsulting/click-dog/internal/config"
	"gopkg.in/yaml.v3"
)

// TestWizard_AcceptAllDefaults walks the wizard pressing Enter at every
// prompt. The result should match defaultWizardAnswers() unchanged — this
// pins the "press-Enter-through-everything" path as a known starting point
// and protects future prompt additions from silently mutating defaults.
func TestWizard_AcceptAllDefaults(t *testing.T) {
	// 10 visible prompts (incl. sidecar/cluster topology); no follow-ups
	// triggered when Splunk HEC stays off, leader election is declined, and
	// topology defaults to sidecar.
	in := strings.NewReader(strings.Repeat("\n", 10))
	var out, errOut bytes.Buffer

	got, inputErr := runWizard(in, &out, &errOut, defaultWizardAnswers())
	if inputErr != nil {
		t.Errorf("did not expect EOF on this input")
	}

	want := defaultWizardAnswers()
	// wizardAnswers contains a []string (KeeperHosts) so == is not valid;
	// check each field explicitly. KeeperHosts stays nil because the HA
	// follow-up is never triggered on the all-defaults path.
	if got.Profile != want.Profile || got.CHHost != want.CHHost ||
		got.CHPort != want.CHPort || got.CHSecure != want.CHSecure ||
		got.OTELCollector != want.OTELCollector || got.OTELService != want.OTELService ||
		got.OTELSecure != want.OTELSecure || got.SplunkHECEnabled != want.SplunkHECEnabled ||
		got.SplunkEndpoint != want.SplunkEndpoint ||
		got.UseClusterQueries != want.UseClusterQueries || len(got.KeeperHosts) != 0 {
		t.Errorf("all-defaults walk should leave answers unchanged\n got: %+v\nwant: %+v", got, want)
	}
	if errOut.Len() != 0 {
		t.Errorf("no error expected on all-defaults walk, got: %q", errOut.String())
	}
}

// TestWizard_FullBranchingFlow exercises every conditional path: TLS on
// both sides, Splunk HEC follow-up, HA with multiple Keeper hosts. Catches
// regressions where adding a new prompt accidentally skips a follow-up.
func TestWizard_FullBranchingFlow(t *testing.T) {
	inputs := []string{
		"paranoid",                    // profile
		"ch.example.com",              // CH host
		"y",                           // CH TLS yes → port default flips to 9440
		"",                            // port: keep flipped default 9440
		"otel.example.com:4317",       // collector
		"my-service",                  // service
		"y",                           // OTEL TLS
		"",                            // OTEL CA: blank → system trust store
		"y",                           // Splunk HEC
		"https://splunk.example:8088", // Splunk endpoint
		"sidecar",                     // topology: sidecar (HA stays a separate question)
		"y",                           // HA
		"keeper1:9181, keeper2:9181, keeper3:9181", // Keeper hosts (with spaces)
	}
	in := strings.NewReader(strings.Join(inputs, "\n") + "\n")
	var out, errOut bytes.Buffer

	got, inputErr := runWizard(in, &out, &errOut, defaultWizardAnswers())
	if inputErr != nil {
		t.Errorf("did not expect EOF on this input")
	}

	if got.Profile != "paranoid" {
		t.Errorf("Profile = %q, want paranoid", got.Profile)
	}
	if got.CHHost != "ch.example.com" {
		t.Errorf("CHHost = %q", got.CHHost)
	}
	if !got.CHSecure {
		t.Error("CHSecure should be true after y answer")
	}
	if got.CHPort != 9440 {
		t.Errorf("CHPort = %d, want 9440 (TLS default flip)", got.CHPort)
	}
	if got.OTELCollector != "otel.example.com:4317" {
		t.Errorf("OTELCollector = %q", got.OTELCollector)
	}
	// TLS is the automatic default for a remote collector, so the "y" that
	// accepts it leaves the choice automatic; the renderer still writes it.
	if got.OTELSecure != nil {
		t.Errorf("OTELSecure = %v, want nil (accepted the automatic default)", *got.OTELSecure)
	}
	if !strings.Contains(renderWizardYAML(got), "      secure: true\n") {
		t.Error("a remote collector must render secure: true")
	}
	if got.OTELCACert != "" {
		t.Errorf("OTELCACert = %q, want empty (blank answer keeps the system trust store)", got.OTELCACert)
	}
	if !got.SplunkHECEnabled || got.SplunkEndpoint != "https://splunk.example:8088" {
		t.Errorf("Splunk HEC not captured: %+v", got)
	}
	if len(got.KeeperHosts) != 3 {
		t.Errorf("Keeper hosts not captured: %v", got.KeeperHosts)
	}
	for i, want := range []string{"keeper1:9181", "keeper2:9181", "keeper3:9181"} {
		if got.KeeperHosts[i] != want {
			t.Errorf("KeeperHosts[%d] = %q, want %q (spaces should be trimmed)", i, got.KeeperHosts[i], want)
		}
	}
}

// TestWizard_ClusterTopologyFlow exercises the cluster branch: choosing cluster
// collects a cluster name + Keeper hosts, sets use_cluster_queries, and derives
// HA (no separate HA question is asked). The rendered YAML must carry the
// cluster keys and the ha.keeper block, and must still parse + validate.
func TestWizard_ClusterTopologyFlow(t *testing.T) {
	inputs := []string{
		"production",                 // profile
		"ch.example.com",             // CH host
		"n",                          // CH TLS
		"9000",                       // port
		"otel.example.com:4317",      // collector
		"svc",                        // service
		"n",                          // OTEL TLS
		"n",                          // Splunk HEC
		"cluster",                    // topology: cluster
		"prod_cluster",               // cluster name
		"keeper1:9181, keeper2:9181", // Keeper hosts
		// NOTE: no HA question — cluster mode derives it.
	}
	in := strings.NewReader(strings.Join(inputs, "\n") + "\n")
	var out, errOut bytes.Buffer

	got, inputErr := runWizard(in, &out, &errOut, defaultWizardAnswers())
	if inputErr != nil {
		t.Fatalf("did not expect EOF; errOut=%s", errOut.String())
	}
	if !got.UseClusterQueries {
		t.Error("UseClusterQueries should be true after cluster topology")
	}
	if got.Cluster != "prod_cluster" {
		t.Errorf("Cluster = %q, want prod_cluster", got.Cluster)
	}
	// Cluster mode collects Keeper hosts (their presence is what enables
	// election — there is no separate HA flag).
	if len(got.KeeperHosts) != 2 || got.KeeperHosts[0] != "keeper1:9181" {
		t.Errorf("KeeperHosts = %v, want [keeper1:9181 keeper2:9181]", got.KeeperHosts)
	}

	// The rendered YAML must carry the cluster keys + keeper block and validate.
	got.CHUser = "default"
	t.Setenv("CLICKHOUSE_PASSWORD", "x")
	yamlOut := renderWizardYAML(got)
	for _, want := range []string{"cluster: prod_cluster", "use_cluster_queries: true", "ha:", "keeper1:9181"} {
		if !strings.Contains(yamlOut, want) {
			t.Errorf("rendered cluster YAML missing %q\n---\n%s", want, yamlOut)
		}
	}
	wizPath := filepath.Join(t.TempDir(), "wiz.yaml")
	if err := os.WriteFile(wizPath, []byte(yamlOut), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(wizPath)
	if err != nil {
		t.Fatalf("cluster wizard YAML failed to load/validate: %v", err)
	}
	if !cfg.ClickHouse.UseClusterQueries || cfg.ClickHouse.Cluster != "prod_cluster" {
		t.Errorf("loaded config cluster keys wrong: use_cluster=%v cluster=%q",
			cfg.ClickHouse.UseClusterQueries, cfg.ClickHouse.Cluster)
	}
	if !cfg.HA.Active() || len(cfg.HA.Keeper.Hosts) != 2 {
		t.Errorf("loaded config HA wrong: active=%v hosts=%v", cfg.HA.Active(), cfg.HA.Keeper.Hosts)
	}
}

// TestWizard_RejectsAndReprompts confirms the re-prompt loops for the three
// validating prompts (profile, yes/no, integer). A typo on any of these must
// NOT wipe the answers the user already typed — the loop pattern is the
// same one used by the simpler promptInteractive.
func TestWizard_RejectsAndReprompts(t *testing.T) {
	inputs := []string{
		"ludicrous", "minimal", // profile: bad → good
		"ch.example.com", // host
		"maybe", "n",     // CH TLS: bad → no
		"oops", "9000", // port: bad → good
		"otel:4317", // collector
		"svc",       // service
		"n",         // OTEL TLS
		"n",         // Splunk HEC
		"sidecar",   // topology
		"n",         // HA
	}
	in := strings.NewReader(strings.Join(inputs, "\n") + "\n")
	var out, errOut bytes.Buffer

	got, inputErr := runWizard(in, &out, &errOut, defaultWizardAnswers())
	if inputErr != nil {
		t.Errorf("did not expect EOF on this input")
	}

	if got.Profile != "minimal" {
		t.Errorf("Profile = %q, want minimal (re-prompt should have accepted 2nd input)", got.Profile)
	}
	if got.CHHost != "ch.example.com" {
		t.Errorf("CHHost not preserved across bad answers: %q", got.CHHost)
	}
	if got.CHPort != 9000 {
		t.Errorf("CHPort = %d, want 9000", got.CHPort)
	}
	// Each invalid answer should have produced a useful error message.
	body := errOut.String()
	for _, want := range []string{"ludicrous", "maybe", "oops"} {
		if !strings.Contains(body, want) {
			t.Errorf("error stream should echo bad input %q; got: %q", want, body)
		}
	}
}

// TestRenderWizardYAML_LoadsForEveryCombination is the strongest contract the
// wizard carries: whatever the user picks, the rendered config must parse
// AND validate via config.LoadConfig. Generating an invalid starter config
// is a worse failure than not having a wizard at all.
func TestRenderWizardYAML_LoadsForEveryCombination(t *testing.T) {
	base := wizardAnswers{
		CHHost:        "ch.example.com",
		CHPort:        9000,
		OTELCollector: "otel.example.com:4317",
		OTELService:   "svc",
	}
	cases := []struct {
		name string
		mut  func(*wizardAnswers)
	}{
		{"minimal/plain", func(a *wizardAnswers) { a.Profile = "minimal" }},
		{"production/plain", func(a *wizardAnswers) { a.Profile = "production" }},
		{"paranoid/plain", func(a *wizardAnswers) { a.Profile = "paranoid" }},
		{"production/ch-tls", func(a *wizardAnswers) { a.Profile = "production"; a.CHSecure = true; a.CHPort = 9440 }},
		{"production/otel-tls", func(a *wizardAnswers) { a.Profile = "production"; a.OTELSecure = boolPtr(true) }},
		{"production/otel-plaintext", func(a *wizardAnswers) { a.Profile = "production"; a.OTELSecure = boolPtr(false) }},
		{"production/otel-loopback-automatic", func(a *wizardAnswers) { a.Profile = "production"; a.OTELCollector = "localhost:4317" }},
		{"production/splunk-hec", func(a *wizardAnswers) {
			a.Profile = "production"
			a.SplunkHECEnabled = true
			a.SplunkEndpoint = "https://splunk:8088"
		}},
		{"paranoid/ha", func(a *wizardAnswers) {
			a.Profile = "paranoid"
			a.KeeperHosts = []string{"keeper1:9181", "keeper2:9181"}
		}},
		{"production/everything", func(a *wizardAnswers) {
			a.Profile = "production"
			a.CHSecure = true
			a.CHPort = 9440
			a.OTELSecure = boolPtr(true)
			a.SplunkHECEnabled = true
			a.SplunkEndpoint = "https://splunk:8088"
			a.KeeperHosts = []string{"k1:9181"}
		}},
	}

	// The Splunk HEC token comes through as ${SPLUNK_HEC_TOKEN} in the
	// rendered config; LoadConfig expands env vars before validating, and
	// an empty token fails validation. Set the var here so the validation
	// path can exercise the wizard's exporter blocks end-to-end.
	t.Setenv("SPLUNK_HEC_TOKEN", "test-token")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := base
			tc.mut(&a)
			content := renderWizardYAML(a)

			path := filepath.Join(t.TempDir(), "wizard.yaml")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatalf("write rendered wizard yaml: %v", err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatalf("wizard config failed to load (%s): %v\n--- rendered ---\n%s", tc.name, err, content)
			}
			if cfg.ClickHouse.Host != a.CHHost {
				t.Errorf("CH host = %q, want %q", cfg.ClickHouse.Host, a.CHHost)
			}
			if a.CHSecure && !cfg.ClickHouse.Secure {
				t.Errorf("CH TLS not propagated to loaded config")
			}
			if a.SplunkHECEnabled && len(cfg.Exporters.SplunkHEC) != 1 {
				t.Errorf("Splunk HEC exporter missing from loaded config: %+v", cfg.Exporters.SplunkHEC)
			}
			if len(a.KeeperHosts) > 0 && !cfg.HA.Active() {
				t.Errorf("HA not active in loaded config")
			}
			if len(a.KeeperHosts) > 0 && len(cfg.HA.Keeper.Hosts) != len(a.KeeperHosts) {
				t.Errorf("Keeper hosts = %v, want %v", cfg.HA.Keeper.Hosts, a.KeeperHosts)
			}
		})
	}
}

// TestWizard_ParityWithProfileTemplates is the single regression gate
// against renderer drift, now that the wizard is the only YAML-emitting
// surface. For each profile, with the optional blocks (TLS, Splunk HEC,
// HA) NOT enabled, the parsed config from the wizard renderer must be
// reflect.DeepEqual to the parsed config from the matching tracked release
// example under examples/. The internal docs copy is checked separately when
// the site tree is present. The earlier version of this test
// hand-listed six fields; that turned out to be the exact size of the
// bug surface (paranoid's clickhouse: hardening was dropped because no
// listed field covered ClickHouse.QueryTimeoutS). DeepEqual catches the
// next divergence of this class automatically.
//
// The example values (`localhost`, `otel.example.com:4317`,
// `click-dog-monitor`, and each profile's default ClickHouse user) match the
// wizardAnswers built below — same input, same output. If you edit the
// examples, mirror the change in the renderer (or vice versa) so this stays
// green.
func TestWizard_ParityWithProfileTemplates(t *testing.T) {
	for _, profile := range []string{"production", "minimal", "paranoid"} {
		t.Run(profile, func(t *testing.T) {
			a := wizardAnswers{
				Profile:       profile,
				CHHost:        "localhost",
				CHPort:        9000,
				OTELCollector: "otel.example.com:4317",
				OTELService:   "click-dog-monitor",
			}
			wizPath := filepath.Join(t.TempDir(), "wiz.yaml")
			if err := os.WriteFile(wizPath, []byte(renderWizardYAML(a)), 0600); err != nil {
				t.Fatal(err)
			}
			wizCfg, err := config.LoadConfig(wizPath)
			if err != nil {
				t.Fatalf("wizard YAML failed to load: %v", err)
			}

			examplePath := filepath.Join("examples", "click-dog-"+profile+".yaml")
			profCfg, err := config.LoadConfig(examplePath)
			if err != nil {
				t.Fatalf("release example %s failed to load: %v", examplePath, err)
			}

			if !reflect.DeepEqual(wizCfg, profCfg) {
				t.Errorf("wizard renderer / examples/ diverge for %q:\nwizard:  %+v\nexample: %+v",
					profile, wizCfg, profCfg)
			}

			// A loopback collector left to the automatic choice gets the
			// rule comment, not a secure key, so editing the address to a
			// remote collector later yields TLS.
			t.Run("loopback-rule-comment", func(t *testing.T) {
				local := a
				local.OTELCollector = "localhost:4317"
				rendered := renderWizardYAML(local)
				if strings.Contains(rendered, "      secure:") {
					t.Fatalf("loopback render carries a secure key:\n%s", rendered)
				}
				if !strings.Contains(rendered, otelSecureRuleComment("      ")) {
					t.Fatalf("loopback render lacks the rule comment:\n%s", rendered)
				}
				for addr, wantTLS := range map[string]bool{"localhost:4317": false, "otel.example.com:4317": true} {
					edited := strings.Replace(rendered, "collector_address: localhost:4317", "collector_address: "+addr, 1)
					path := filepath.Join(t.TempDir(), "edited.yaml")
					if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
						t.Fatal(err)
					}
					cfg, err := config.LoadConfig(path)
					if err != nil {
						t.Fatalf("%s: %v", addr, err)
					}
					if got := cfg.Exporters.OTEL[0].Secure; got != wantTLS {
						t.Errorf("collector %s: Secure = %v, want %v", addr, got, wantTLS)
					}
				}
			})

			t.Run("docs-copy", func(t *testing.T) {
				requireInternalDocs(t)
				docsPath := filepath.Join("docs", "examples", "click-dog-"+profile+".yaml")
				docsCfg, err := config.LoadConfig(docsPath)
				if err != nil {
					t.Fatalf("documentation example %s failed to load: %v", docsPath, err)
				}
				if !reflect.DeepEqual(profCfg, docsCfg) {
					t.Errorf("release and documentation examples diverge for %q:\nrelease: %+v\ndocs:    %+v",
						profile, profCfg, docsCfg)
				}
			})
		})
	}
}

// blacklistOpsRe matches one quoted item of a blacklist_operations list,
// whether the line is active (`  - "X"`) or commented (`#     - "X"`).
var blacklistOpsRe = regexp.MustCompile(`^\s*#?\s*-\s*"([^"]+)"\s*$`)

// extractBlacklistOps returns the operation names under the
// blacklist_operations: key in a rendered YAML fragment, in order. It reads
// only the list's own lines and stops at the first line that is not a quoted
// item, so the blacklist_queries entries above it and any list further down
// the file are left out. An item it cannot read ends the list early, which
// shows as drift from production's parsed list.
func extractBlacklistOps(block string) []string {
	_, ops, _ := strings.Cut(block, "blacklist_operations:")
	lines := strings.Split(ops, "\n")
	var out []string
	for _, line := range lines[1:] {
		m := blacklistOpsRe.FindStringSubmatch(line)
		if m == nil {
			break
		}
		out = append(out, m[1])
	}
	return out
}

// quotedListItemRe matches any quoted YAML list item; used for blacklist_queries
// patterns, which (unlike op names) carry regex metacharacters like ^ . * \.
var quotedListItemRe = regexp.MustCompile(`(?m)^\s*#?\s*-\s*"(.+)"\s*$`)

// extractBlacklistQueries returns the quoted patterns under blacklist_queries:,
// scoped to that section — it stops at blacklist_operations:, which follows it
// in every block that carries both.
func extractBlacklistQueries(block string) []string {
	_, after, found := strings.Cut(block, "blacklist_queries:")
	if !found {
		return nil
	}
	if before, _, ok := strings.Cut(after, "blacklist_operations:"); ok {
		after = before
	}
	var out []string
	for _, m := range quotedListItemRe.FindAllStringSubmatch(after, -1) {
		out = append(out, m[1])
	}
	return out
}

// TestBlacklistOpsConsistentAcrossProfiles closes the drift gap called out in
// review: the engine-internal operation list is hand-copied across renderer
// profiles and the matching public examples. The parity gate is
// blind to comment text (and doesn't diff active lists op-by-op), so without
// this a copy could silently diverge from production. Assert every source
// carries the identical list, in the same order.
func TestBlacklistOpsConsistentAcrossProfiles(t *testing.T) {
	prod := extractBlacklistOps(monitorSectionForProfile("production"))
	if len(prod) == 0 {
		t.Fatal("no ops extracted from production block — the rendered format changed; update extractBlacklistOps")
	}
	// The scanner must read every entry a YAML parser does, or an entry it
	// cannot match cuts the list short in every source alike and the
	// comparison below still passes.
	var parsed struct {
		Filters struct {
			BlacklistOperations []string `yaml:"blacklist_operations"`
		} `yaml:"filters"`
	}
	if err := yaml.Unmarshal([]byte(monitorSectionForProfile("production")), &parsed); err != nil {
		t.Fatalf("parse production block: %v", err)
	}
	if !reflect.DeepEqual(prod, parsed.Filters.BlacklistOperations) {
		t.Fatalf("extractBlacklistOps missed entries: scanned %v, YAML has %v; widen blacklistOpsRe", prod, parsed.Filters.BlacklistOperations)
	}

	readExample := func(root, profile string) string {
		b, err := os.ReadFile(filepath.Join(root, "click-dog-"+profile+".yaml"))
		if err != nil {
			t.Fatalf("read %s example: %v", profile, err)
		}
		return string(b)
	}

	opSources := []struct{ name, block string }{
		{"minimal profile (commented)", monitorSectionForProfile("minimal")},
		{"paranoid profile (active)", monitorSectionForProfile("paranoid")},
		{"examples/click-dog-minimal.yaml", readExample("examples", "minimal")},
		{"examples/click-dog-paranoid.yaml", readExample("examples", "paranoid")},
	}
	if internalTreePresent(t, filepath.Join("docs", "examples"), "documentation examples") {
		opSources = append(opSources,
			struct{ name, block string }{"docs/examples/click-dog-minimal.yaml", readExample(filepath.Join("docs", "examples"), "minimal")},
			struct{ name, block string }{"docs/examples/click-dog-paranoid.yaml", readExample(filepath.Join("docs", "examples"), "paranoid")},
		)
	}
	for _, src := range opSources {
		if got := extractBlacklistOps(src.block); !reflect.DeepEqual(prod, got) {
			t.Errorf("%s blacklist drifted from production:\n production=%v\n %s=%v", src.name, prod, src.name, got)
		}
	}
}

// TestStarterConfigs_QueryBlacklist pins the configuration spec's "Standard
// starter configs set no query blacklist": under one, every topology withholds
// the remote work of every distributed query. Paranoid sets
// it, with the same patterns in each copy and a comment on that cost.
func TestStarterConfigs_QueryBlacklist(t *testing.T) {
	read := func(path ...string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(path...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	standard := map[string]string{
		"examples/click-dog-production.yaml": read("examples", "click-dog-production.yaml"),
		"rendered minimal profile":           monitorSectionForProfile("minimal"),
		"rendered production profile":        monitorSectionForProfile("production"),
		"examples/click-dog-minimal.yaml":    read("examples", "click-dog-minimal.yaml"),
		"config.yaml.example":                read("config.yaml.example"),
		"deploy/ansible click-dog.yaml.j2":   read("deploy", "ansible", "templates", "click-dog.yaml.j2"),
		"deploy/kubernetes/configmap.yaml":   read("deploy", "kubernetes", "configmap.yaml"),
		"deploy docker click-dog.yaml.tmpl":  read("internal", "deploy", "template", "docker", "click-dog.yaml.tmpl"),
		"deploy k8s configmap.yaml.tmpl":     read("internal", "deploy", "template", "k8s", "configmap.yaml.tmpl"),
	}
	paranoid := map[string]string{"examples/click-dog-paranoid.yaml": read("examples", "click-dog-paranoid.yaml")}
	if internalTreePresent(t, filepath.Join("docs", "examples"), "documentation examples") {
		standard["docs/examples/click-dog-production.yaml"] = read("docs", "examples", "click-dog-production.yaml")
		standard["docs/examples/click-dog-minimal.yaml"] = read("docs", "examples", "click-dog-minimal.yaml")
		paranoid["docs/examples/click-dog-paranoid.yaml"] = read("docs", "examples", "click-dog-paranoid.yaml")
	}
	active := regexp.MustCompile(`(?m)^\s*blacklist_queries:`)
	for name, text := range standard {
		if active.MatchString(text) {
			t.Errorf("%s sets blacklist_queries", name)
		}
	}

	rendered := monitorSectionForProfile("paranoid")
	want := extractBlacklistQueries(rendered)
	if !active.MatchString(rendered) || len(want) == 0 {
		t.Fatalf("the paranoid profile sets no blacklist_queries:\n%s", rendered)
	}
	paranoid["rendered paranoid profile"] = rendered
	for name, text := range paranoid {
		if got := extractBlacklistQueries(text); !reflect.DeepEqual(want, got) {
			t.Errorf("%s blacklist_queries = %v, want the rendered profile's %v", name, got, want)
		}
		before, _, _ := strings.Cut(text, "  blacklist_queries:")
		if flat := strings.Join(strings.Fields(strings.ReplaceAll(before, "#", "")), " "); !strings.Contains(flat,
			"a distributed query's spans are exported only from the server the client sent it to") {
			t.Errorf("%s does not say beside blacklist_queries which spans it withholds", name)
		}
	}
}

// TestRunInitWizard_RefusesOverwrite checks that the wizard respects the same
// overwrite-protection contract as runInit. A user re-running `init --wizard`
// over an existing config should see the same "use --force" message.
func TestRunInitWizard_RefusesOverwrite(t *testing.T) {
	if os.Getenv("CLICK_DOG_TEST_WIZARD_OVERWRITE") == "1" {
		dir := os.Getenv("CLICK_DOG_TEST_DIR")
		output := filepath.Join(dir, "click-dog.yaml")
		// Pre-create the file so the wizard's overwrite check trips. If the
		// WriteFile itself fails (unwritable temp dir), the subprocess would
		// otherwise proceed past the absent overwrite-check, write a fresh
		// file, and exit 0 — making the parent's "expected non-zero exit"
		// assertion fail for the wrong reason. Fail loud here instead.
		if err := os.WriteFile(output, []byte("existing"), 0600); err != nil {
			t.Fatalf("setup: pre-create existing file: %v", err)
		}
		// All-defaults walk: 9 blank lines.
		in := strings.NewReader(strings.Repeat("\n", 9))
		fs := flag.NewFlagSet("init", flag.ContinueOnError)
		os.Exit(runInitWizard(in, os.Stdout, os.Stderr, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "production", output, false))
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestRunInitWizard_RefusesOverwrite") //nolint:gosec // Args[0] is the test binary, not user input.
	cmd.Env = append(os.Environ(),
		"CLICK_DOG_TEST_WIZARD_OVERWRITE=1",
		"CLICK_DOG_TEST_DIR="+dir,
	)
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected non-zero exit, got err=%v, out=%s", err, out)
	}
	body := string(out)
	if !strings.Contains(body, "already exists") {
		t.Errorf("expected overwrite refusal message, got: %s", body)
	}
}

// TestRunInitWizard_RefusesWriteOnTruncatedStdin pins the new EOF-detection
// behavior: if stdin closes before the wizard has heard back on every
// question, runInitWizard must NOT silently write a half-defaulted config.
// Subprocess pattern (matching TestRunInitWizard_RefusesOverwrite) because
// runInitWizard os.Exits on the EOF branch.
func TestRunInitWizard_RefusesWriteOnTruncatedStdin(t *testing.T) {
	if os.Getenv("CLICK_DOG_TEST_WIZARD_EOF") == "1" {
		dir := os.Getenv("CLICK_DOG_TEST_DIR")
		output := filepath.Join(dir, "click-dog.yaml")
		// Only 3 lines of input — far short of the wizard's 9-prompt baseline.
		in := strings.NewReader("\n\n\n")
		fs := flag.NewFlagSet("init", flag.ContinueOnError)
		os.Exit(runInitWizard(in, os.Stdout, os.Stderr, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "production", output, false))
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestRunInitWizard_RefusesWriteOnTruncatedStdin") //nolint:gosec // Args[0] is the test binary, not user input.
	cmd.Env = append(os.Environ(),
		"CLICK_DOG_TEST_WIZARD_EOF=1",
		"CLICK_DOG_TEST_DIR="+dir,
	)
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected non-zero exit on truncated stdin, got err=%v, out=%s", err, out)
	}
	if !strings.Contains(string(out), "stdin closed before") {
		t.Errorf("expected EOF refusal message, got: %s", out)
	}
	// Most important assertion: the file must NOT have been written.
	if _, statErr := os.Stat(filepath.Join(dir, "click-dog.yaml")); statErr == nil {
		t.Errorf("config file was written despite truncated stdin — EOF guard failed")
	}
}

// TestRunInitWizard_RefusesOverlongLine is the `init --wizard </dev/zero`
// case: an answer with no newline is refused after maxPromptLineBytes, the
// wizard stops, and nothing is written. The endless input is a LimitReader so
// a regression fails the byte count instead of exhausting memory.
func TestRunInitWizard_RefusesOverlongLine(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source io.Reader
	}{
		{"endless line", zeroReader{}},
		{"over-long second answer", io.MultiReader(strings.NewReader("production\n"), repeatByteReader('h'))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "click-dog.yaml")
			input := &countingReader{r: io.LimitReader(tc.source, 1<<20)}
			fs := flag.NewFlagSet("init", flag.ContinueOnError)
			var errOut bytes.Buffer
			code := runInitWizard(input, io.Discard, &errOut, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "production", output, false)
			if code != 1 {
				t.Fatalf("exit = %d, want 1; stderr: %s", code, errOut.String())
			}
			if want := "input line is longer than 4096 bytes; not writing " + output; !strings.Contains(errOut.String(), want) {
				t.Errorf("stderr = %q, want it to contain %q", errOut.String(), want)
			}
			if _, err := os.Stat(output); err == nil {
				t.Error("config file was written despite an over-long answer")
			}
			if input.n > 2*maxPromptLineBytes+64 {
				t.Errorf("read %d bytes, want at most %d", input.n, 2*maxPromptLineBytes+64)
			}
		})
	}
}

// TestPromptInteractive_RefusesOverlongLine covers the short init prompt.
func TestPromptInteractive_RefusesOverlongLine(t *testing.T) {
	chHost, collector, service, profile := "h", "c:4317", "s", "production"
	input := &countingReader{r: io.LimitReader(zeroReader{}, 1<<20)}
	err := promptInteractive(input, io.Discard, io.Discard, &chHost, &collector, &service, &profile)
	if !errors.Is(err, errPromptLineTooLong) {
		t.Fatalf("err = %v, want errPromptLineTooLong", err)
	}
	if chHost != "h" {
		t.Errorf("chHost = %q, want the default kept", chHost)
	}
	if input.n > 2*maxPromptLineBytes {
		t.Errorf("read %d bytes, want at most %d", input.n, 2*maxPromptLineBytes)
	}
}

// TestRunInitWizard_ForceOverwrite confirms --force lets the wizard replace
// an existing file and emits the same "existing file replaced" cue as runInit.
func TestRunInitWizard_ForceOverwrite(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "click-dog.yaml")
	if err := os.WriteFile(output, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	in := strings.NewReader(strings.Repeat("\n", 10))
	var out bytes.Buffer
	fs := flag.NewFlagSet("init", flag.ContinueOnError)

	runInitWizard(in, &out, io.Discard, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "production", output, true)

	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == "old" {
		t.Error("file was not overwritten")
	}
	if !strings.Contains(out.String(), "existing file replaced") {
		t.Errorf("expected force-overwrite notice, got: %q", out.String())
	}
}

// TestSplitAndTrim pins the comma-split helper used for Keeper hosts: empty
// entries dropped, surrounding whitespace stripped.
func TestSplitAndTrim(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"a", []string{"a"}},
		{"a,b", []string{"a", "b"}},
		{"a, b ,c", []string{"a", "b", "c"}},
		{"", []string{}},
		{",,", []string{}},
		{"a,,b", []string{"a", "b"}},
	}
	for _, tt := range tests {
		got := splitAndTrim(tt.in)
		// Normalize nil to []string{} so DeepEqual treats them identically;
		// the contract callers care about is "len(result) > 0", not "nil
		// vs. empty slice".
		if got == nil {
			got = []string{}
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("splitAndTrim(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// TestWizard_KeeperHostsRequiredForElection exercises the empty-hosts
// re-prompt loop: once the user opts into leader election, an answer that
// parses to zero hosts (e.g. ", , ,") must NOT produce an empty ha block —
// hosts presence is what enables election, so zero hosts would silently leave
// the instance ungated. The user gets re-prompted until they supply a host.
func TestWizard_KeeperHostsRequiredForElection(t *testing.T) {
	// NOTE: empty input ("") at the Keeper-hosts prompt accepts the *default*
	// (localhost:9181) rather than producing zero hosts — that's
	// promptString's documented contract and matches every other prompt.
	// To trigger the re-prompt loop, the user has to type something that
	// parses to zero hosts (e.g. ", , ," or pure whitespace).
	inputs := []string{
		"production",     // profile
		"ch.example.com", // host
		"n",              // CH TLS
		"9000",           // port
		"otel:4317",      // collector
		"svc",            // service
		"n",              // OTEL TLS
		"n",              // Splunk HEC
		"sidecar",        // topology
		"y",              // HA enabled
		",,,",            // parses to zero hosts, should re-prompt
		" , , ",          // pure-whitespace-and-commas, also zero, should re-prompt
		"k1:9181",        // finally a real host
	}
	in := strings.NewReader(strings.Join(inputs, "\n") + "\n")
	var out, errOut bytes.Buffer

	got, inputErr := runWizard(in, &out, &errOut, defaultWizardAnswers())
	if inputErr != nil {
		t.Errorf("did not expect EOF on this input")
	}

	if len(got.KeeperHosts) != 1 || got.KeeperHosts[0] != "k1:9181" {
		t.Errorf("KeeperHosts = %v, want [k1:9181]", got.KeeperHosts)
	}
	// The error stream should mention the required-hosts message twice
	// (one for each rejected empty answer).
	if want := "at least one Keeper host"; strings.Count(errOut.String(), want) < 2 {
		t.Errorf("expected re-prompt error %q at least twice, got: %q", want, errOut.String())
	}
}

// TestRenderWizardYAML_EscapesScalars confirms that adversarial user input
// (YAML indicator characters, leading whitespace, inline `#`) survives the
// renderer without breaking the parser. Before yamlScalar was wired in,
// values like "foo # comment" silently produced a YAML comment and dropped
// the trailing text from the parsed config.
func TestRenderWizardYAML_EscapesScalars(t *testing.T) {
	t.Setenv("SPLUNK_HEC_TOKEN", "test")
	tests := []struct {
		name    string
		field   string
		value   string
		extract func(*config.Config) string
	}{
		{"host with # ", "host", "ch.example.com # not a comment", func(c *config.Config) string { return c.ClickHouse.Host }},
		{"host with leading space", "host", " ch.example.com", func(c *config.Config) string { return c.ClickHouse.Host }},
		{"service with colon-space", "service", "svc: with colon", func(c *config.Config) string { return c.Exporters.OTEL[0].ServiceName }},
		{"service with ampersand", "service", "&anchor-looking", func(c *config.Config) string { return c.Exporters.OTEL[0].ServiceName }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := wizardAnswers{
				Profile:       "production",
				CHHost:        "ch.example.com",
				CHPort:        9000,
				OTELCollector: "otel:4317",
				OTELService:   "svc",
			}
			switch tt.field {
			case "host":
				a.CHHost = tt.value
			case "service":
				a.OTELService = tt.value
			}

			path := filepath.Join(t.TempDir(), "esc.yaml")
			if err := os.WriteFile(path, []byte(renderWizardYAML(a)), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatalf("rendered YAML failed to parse: %v", err)
			}
			if got := tt.extract(cfg); got != tt.value {
				t.Errorf("round-trip lost data: got %q, want %q (rendered file may be unsafely concatenated)", got, tt.value)
			}
		})
	}
}

// TestMonitorSectionForProfile_PanicsOnUnknown locks in the loud-failure
// contract: extending the `profiles` registry without adding a matching
// case here would have silently handed the user a production-tuned
// starter under a different name. The panic surfaces the registry/wizard
// mismatch with a clear message pointing at the missing case.
func TestMonitorSectionForProfile_PanicsOnUnknown(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic on unknown profile")
		}
		msg, ok := r.(string)
		if !ok || !strings.Contains(msg, "ludicrous") {
			t.Errorf("panic message should mention the unknown profile, got: %v", r)
		}
	}()
	_ = monitorSectionForProfile("ludicrous")
}

// TestRunInitWizard_OverwriteCheckFiresBeforePrompts is the UX-fix test:
// stat-then-prompt order means a user who runs `init --wizard` over an
// existing config gets the refusal IMMEDIATELY, without typing answers
// to nine questions that are about to be thrown away. The empty stdin
// would otherwise EOF on the very first prompt — if the stat check ran
// late, we'd see the EOF error instead of the overwrite error. Both
// would exit non-zero, but the error message tells us which gate caught
// the call.
func TestRunInitWizard_OverwriteCheckFiresBeforePrompts(t *testing.T) {
	if os.Getenv("CLICK_DOG_TEST_WIZARD_FAILFAST") == "1" {
		dir := os.Getenv("CLICK_DOG_TEST_DIR")
		output := filepath.Join(dir, "click-dog.yaml")
		if err := os.WriteFile(output, []byte("pre-existing"), 0600); err != nil {
			t.Fatalf("setup: pre-create existing file: %v", err)
		}
		// Empty stdin: if the overwrite check fired AFTER the wizard,
		// the EOF-detection guard would trip first and we'd see the
		// "stdin closed" message instead of the "already exists" one.
		in := strings.NewReader("")
		fs := flag.NewFlagSet("init", flag.ContinueOnError)
		os.Exit(runInitWizard(in, os.Stdout, os.Stderr, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "production", output, false))
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestRunInitWizard_OverwriteCheckFiresBeforePrompts") //nolint:gosec // Args[0] is the test binary, not user input.
	cmd.Env = append(os.Environ(),
		"CLICK_DOG_TEST_WIZARD_FAILFAST=1",
		"CLICK_DOG_TEST_DIR="+dir,
	)
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected non-zero exit, got err=%v, out=%s", err, out)
	}
	body := string(out)
	if !strings.Contains(body, "already exists") {
		t.Errorf("overwrite check must fire before prompts: expected 'already exists' but got: %s", body)
	}
	// Pre-existing contents must be untouched.
	data, _ := os.ReadFile(filepath.Join(dir, "click-dog.yaml"))
	if string(data) != "pre-existing" {
		t.Errorf("pre-existing file mutated: %q", data)
	}
}

// TestRunInitWizard_RejectsInvalidProfileFlag confirms the --profile flag
// is validated before the wizard begins. Without this, an invalid value
// would appear as the seeded default ("Profile (...) [ludicrous]:") and
// pressing Enter would let it through into renderWizardYAML, which would
// then panic at monitor-block selection — a much worse diagnostic.
func TestRunInitWizard_RejectsInvalidProfileFlag(t *testing.T) {
	if os.Getenv("CLICK_DOG_TEST_WIZARD_BAD_PROFILE") == "1" {
		dir := os.Getenv("CLICK_DOG_TEST_DIR")
		output := filepath.Join(dir, "click-dog.yaml")
		fs := flag.NewFlagSet("init", flag.ContinueOnError)
		os.Exit(runInitWizard(strings.NewReader(""), os.Stdout, os.Stderr, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "ludicrous", output, false))
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestRunInitWizard_RejectsInvalidProfileFlag") //nolint:gosec // Args[0] is the test binary, not user input.
	cmd.Env = append(os.Environ(),
		"CLICK_DOG_TEST_WIZARD_BAD_PROFILE=1",
		"CLICK_DOG_TEST_DIR="+dir,
	)
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected non-zero exit, got err=%v, out=%s", err, out)
	}
	body := string(out)
	if !strings.Contains(body, `unknown profile "ludicrous"`) {
		t.Errorf("expected unknown-profile error, got: %s", body)
	}
	for _, name := range []string{"production", "minimal", "paranoid"} {
		if !strings.Contains(body, name) {
			t.Errorf("error should list valid profile %q, got: %s", name, body)
		}
	}
}

// TestRunInit_WizardDispatch covers the --wizard branch in runInit itself,
// not just runInitWizard in isolation. Previously the dispatch was only
// reached by the binary in production; this test forces a full
// runInit(["--wizard", ...]) invocation through the subprocess pattern
// and asserts the wizard's identifying banner appears in output AND the
// rendered file contains the wizard's marker comment.
func TestRunInit_WizardDispatch(t *testing.T) {
	if os.Getenv("CLICK_DOG_TEST_RUNINIT_WIZARD") == "1" {
		dir := os.Getenv("CLICK_DOG_TEST_DIR")
		output := filepath.Join(dir, "click-dog.yaml")
		// runInit reads os.Stdin directly. The subprocess gets its stdin
		// piped from the parent (set below) — 9 newlines walks the
		// wizard's prompts at all defaults.
		runInit([]string{"--wizard", "--output", output}, os.Stdout, os.Stderr)
		return
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestRunInit_WizardDispatch") //nolint:gosec // Args[0] is the test binary, not user input.
	cmd.Env = append(os.Environ(),
		"CLICK_DOG_TEST_RUNINIT_WIZARD=1",
		"CLICK_DOG_TEST_DIR="+dir,
	)
	cmd.Stdin = strings.NewReader(strings.Repeat("\n", 10))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("runInit(--wizard) exited non-zero: err=%v, out=%s", err, out)
	}
	if !strings.Contains(string(out), "click-dog configurator") {
		t.Errorf("expected wizard banner in runInit --wizard output, got: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "click-dog.yaml")); err != nil {
		t.Fatalf("wizard branch did not write the output file: %v", err)
	}
	// The wizard-branch signal is the summary block printed AFTER the file
	// is written; renderWizardYAML's file banner is now schema-only since
	// both `click-dog init` paths share the same renderer.
	if !strings.Contains(string(out), "Configured:") {
		t.Errorf("expected wizard summary block in runInit --wizard output, got: %s", out)
	}
}

// TestPromptInt_BoundsCheck pins the [min, max] enforcement: values
// outside the range re-prompt rather than slide through to write a
// config the binary will reject on first start. The port range
// [1, 65535] mirrors the LoadConfig validator at
// internal/config/config.go:532; this test guards the wizard side of
// that contract so the two stay aligned.
func TestPromptInt_BoundsCheck(t *testing.T) {
	tests := []struct {
		name   string
		inputs string
		want   int
	}{
		{"in-range single", "8080\n", 8080},
		{"above max → reject → in-range", "99999\n8080\n", 8080},
		{"below min → reject → in-range", "0\n443\n", 443},
		{"non-numeric → reject → in-range", "ninethousand\n9000\n", 9000},
		{"min boundary accepted", "1\n", 1},
		{"max boundary accepted", "65535\n", 65535},
		{"empty input keeps default", "\n", 9000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &wizPrompter{r: bufio.NewReader(strings.NewReader(tt.inputs))}
			var out, errOut bytes.Buffer
			got := promptInt(w, &out, &errOut, "port", 9000, 1, 65535)
			if got != tt.want {
				t.Errorf("promptInt(...) = %d, want %d (inputs=%q)", got, tt.want, tt.inputs)
			}
			// Re-prompt cases should mention the legal range in the error
			// stream so the user knows what to type.
			if strings.Contains(tt.name, "reject") && !strings.Contains(errOut.String(), "between 1 and 65535") {
				t.Errorf("expected range hint in error stream, got: %q", errOut.String())
			}
		})
	}
}

// TestWriteWizardSummary pins the post-write Configured: block. Pure function,
// no subprocess needed — just a writer and a struct. Each sub-case covers one
// branch (TLS flags, Splunk, HA) so a regression that breaks one row stays
// localised.
func TestWriteWizardSummary(t *testing.T) {
	tests := []struct {
		name    string
		answers wizardAnswers
		want    []string // substrings that MUST appear
		notWant []string // substrings that MUST NOT appear
	}{
		{
			name: "minimal — no TLS, no Splunk, no HA",
			answers: wizardAnswers{
				CHHost: "ch-node-1", CHPort: 9000,
				OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
			},
			want: []string{
				"Configured:",
				"ClickHouse  ch-node-1:9000",
				"OTEL        otel:4317",
				`service "click-dog-monitor"`,
				"Topology    sidecar",
			},
			notWant: []string{"(TLS)", "Splunk HEC", "HA"},
		},
		{
			name: "cluster topology — leader-gated, keeper hosts",
			answers: wizardAnswers{
				CHHost: "ch", CHPort: 9000,
				OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
				UseClusterQueries: true, Cluster: "main",
				KeeperHosts: []string{"k1:9181"},
			},
			want: []string{
				`Topology    cluster "main"`,
				"leader-gated",
				"HA          leader election — keeper k1:9181",
			},
		},
		{
			name: "ClickHouse + OTEL both TLS",
			answers: wizardAnswers{
				CHHost: "ch.prod", CHPort: 9440, CHSecure: true,
				OTELCollector: "otel.prod:4317", OTELService: "click-dog-monitor", OTELSecure: boolPtr(true),
			},
			want: []string{
				"ClickHouse  ch.prod:9440 (TLS)",
				"OTEL        otel.prod:4317 via TLS (explicit) — ",
			},
		},
		{
			name: "Splunk HEC branch",
			answers: wizardAnswers{
				CHHost: "ch", CHPort: 9000,
				OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
				SplunkHECEnabled: true, SplunkEndpoint: "https://splunk:8088",
			},
			want: []string{"Splunk HEC  https://splunk:8088"},
		},
		{
			name: "HA branch — keeper hosts joined",
			answers: wizardAnswers{
				CHHost: "ch", CHPort: 9000,
				OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
				KeeperHosts: []string{"k1:9181", "k2:9181", "k3:9181"},
			},
			want: []string{"HA          leader election — keeper k1:9181,k2:9181,k3:9181"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			writeWizardSummary(&out, tc.answers)
			body := out.String()
			for _, w := range tc.want {
				if !strings.Contains(body, w) {
					t.Errorf("summary missing %q\n--- got ---\n%s", w, body)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(body, nw) {
					t.Errorf("summary should not contain %q in the no-branch case\n--- got ---\n%s", nw, body)
				}
			}
		})
	}
}

// TestWriteWizardNextSteps_ConfigFlagSuppression pins the --config each
// suggested command carries and the step-6 remote-deploy bullet. Only the
// canonical /etc install path, which ResolveConfigPath tries first, drops
// --config. The bare relative default is passed as ./click-dog.yaml, because
// --config click-dog.yaml counts as no --config and would read
// /etc/click-dog/click-dog.yaml first. Step 6 is hidden for both of those
// paths and shown for any other. Also locks the install.sh -f handoff text
// against regressions.
func TestWriteWizardNextSteps_ConfigFlagSuppression(t *testing.T) {
	tests := []struct {
		name       string
		outputPath string
		wantFlag   string // the --config every command carries; "" means none
		wantStep6  bool
	}{
		{name: "default relative path", outputPath: "click-dog.yaml", wantFlag: "--config ./click-dog.yaml"},
		{name: "leading ./ on default", outputPath: "./click-dog.yaml", wantFlag: "--config ./click-dog.yaml"},
		{name: "canonical /etc install path", outputPath: "/etc/click-dog/click-dog.yaml"},
		{name: "non-default path", outputPath: "/tmp/cd-demo.yaml", wantFlag: "--config /tmp/cd-demo.yaml", wantStep6: true},
	}

	// The install commands appear only for a YAML that reads the password
	// from the file install.sh writes.
	answers := wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
		CHPasswordFile: installerSecretFile,
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			writeWizardNextSteps(&out, answers, tc.outputPath)
			body := out.String()
			// Steps 2-5 each run click-dog against the YAML just written.
			for _, command := range []string{"click-dog check", "click-dog test export", "click-dog test tracing"} {
				want := command
				if tc.wantFlag != "" {
					want += " " + tc.wantFlag
				}
				if !strings.Contains(body, "       "+want+"\n") {
					t.Errorf("outputPath=%q: want the line %q, got:\n%s", tc.outputPath, want, body)
				}
			}
			if tc.wantFlag == "" && strings.Contains(body, "-config ") {
				t.Errorf("outputPath=%q: no command should pass --config, got:\n%s", tc.outputPath, body)
			}
			if regexp.MustCompile(`--?config[ =]click-dog\.yaml(\s|$)`).MatchString(body) {
				t.Errorf("outputPath=%q: --config click-dog.yaml is the flag's default and reads /etc/click-dog/click-dog.yaml first, got:\n%s", tc.outputPath, body)
			}
			// Step 6 is the remote-deploy handoff to `install.sh install -f`.
			hasStep6 := strings.Contains(body, "install.sh install -f")
			if hasStep6 != tc.wantStep6 {
				t.Errorf("outputPath=%q: step 6 (install.sh -f handoff) presence = %v, want %v\n--- got ---\n%s",
					tc.outputPath, hasStep6, tc.wantStep6, body)
			}
			if tc.wantStep6 {
				// Step 6 must reference the file the user actually wrote, by basename,
				// so a copy-paste lands a sensibly-named file in /tmp on the remote.
				wantBase := filepath.Base(tc.outputPath)
				if !strings.Contains(body, "/tmp/"+wantBase) {
					t.Errorf("step 6 should reference /tmp/%s on the remote, got:\n%s", wantBase, body)
				}
				// Copy only the rendered YAML, then fetch the current installer on the
				// target. The installer chooses the target architecture and verifies the
				// downloaded archive checksum without making cosign a prerequisite.
				if !strings.Contains(body, "scp "+tc.outputPath+" HOST:/tmp/") {
					t.Errorf("step 6 should copy the rendered YAML to the target, got:\n%s", body)
				}
				if !strings.Contains(body, "releases/latest/download/install.sh -o /tmp/install.sh") {
					t.Errorf("step 6 should download the current installer on the target, got:\n%s", body)
				}
				if !strings.Contains(body, "Cosign is recommended, not required") {
					t.Errorf("step 6 should explain optional publisher authentication, got:\n%s", body)
				}
				if strings.Contains(body, "scp "+tc.outputPath+" install.sh") {
					t.Errorf("step 6 should not copy a potentially stale installer, got:\n%s", body)
				}
				if strings.Contains(body, "scp click-dog ") {
					t.Errorf("step 6 should not scp a laptop binary (cross-arch hazard), got:\n%s", body)
				}
			}
			// Splunk env var only when SplunkHECEnabled.
			if strings.Contains(body, "SPLUNK_HEC_TOKEN") {
				t.Errorf("SPLUNK_HEC_TOKEN should not appear when Splunk is disabled:\n%s", body)
			}
		})
	}
}

// TestWriteWizardNextSteps_SplunkBranch pins the Splunk-on path: the
// SPLUNK_HEC_TOKEN export appears under step 1 only when SplunkHECEnabled.
func TestWriteWizardNextSteps_SplunkBranch(t *testing.T) {
	var out bytes.Buffer
	writeWizardNextSteps(&out, wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
		SplunkHECEnabled: true, SplunkEndpoint: "https://splunk:8088",
	}, "click-dog.yaml")
	body := out.String()
	// One line reads both: pasted as two lines into a shell without
	// bracketed paste, the first read would take the second line as the
	// password.
	if !strings.Contains(body, "       IFS= read -rs CLICKHOUSE_PASSWORD && IFS= read -rs SPLUNK_HEC_TOKEN && export CLICKHOUSE_PASSWORD SPLUNK_HEC_TOKEN\n") {
		t.Errorf("env password and Splunk: want one read -rs line for both, got:\n%s", body)
	}
	if n := strings.Count(body, "IFS= read -rs"); n != 2 {
		t.Errorf("want IFS= read -rs twice, on the one line, got %d:\n%s", n, body)
	}
	if !strings.Contains(body, "read waits for the ClickHouse password and Enter, then the Splunk HEC token and Enter, and shows nothing:") {
		t.Errorf("the line before the reads should name what each waits for, in order, got:\n%s", body)
	}
	// A secret typed after NAME= lands in shell history.
	if regexp.MustCompile(`(CLICKHOUSE_PASSWORD|SPLUNK_HEC_TOKEN)=`).MatchString(body) {
		t.Errorf("step 1 has the operator type a secret after NAME=, got:\n%s", body)
	}
	// Step 1 must list both env vars, with the Splunk one after CLICKHOUSE_PASSWORD.
	chIdx := strings.Index(body, "CLICKHOUSE_PASSWORD")
	spIdx := strings.Index(body, "SPLUNK_HEC_TOKEN")
	if chIdx < 0 || spIdx < 0 || spIdx < chIdx {
		t.Errorf("expected CLICKHOUSE_PASSWORD before SPLUNK_HEC_TOKEN in step 1, got:\n%s", body)
	}

	// The password alone.
	out.Reset()
	writeWizardNextSteps(&out, wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
	}, "click-dog.yaml")
	body = out.String()
	for _, want := range []string{
		"       read waits for the ClickHouse password and Enter, and shows nothing:\n",
		"       IFS= read -rs CLICKHOUSE_PASSWORD && export CLICKHOUSE_PASSWORD\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("env password only: want %q, got:\n%s", want, body)
		}
	}
}

// TestWriteWizardNextSteps_PasswordFileBranch pins the file-based-secret path:
// when CHPasswordFile is set, step 1 must tell the operator to WRITE the secret
// to that file (mode 0600) rather than export CLICKHOUSE_PASSWORD — the systemd
// unit install.sh generates no longer injects the password via the environment.
func TestWriteWizardNextSteps_PasswordFileBranch(t *testing.T) {
	var out bytes.Buffer
	writeWizardNextSteps(&out, wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
		CHPasswordFile: "/etc/click-dog/.secret",
	}, "click-dog.yaml")
	body := out.String()
	if !strings.Contains(body, "write the ClickHouse password to /etc/click-dog/.secret") {
		t.Errorf("file-secret path: expected a write-to-file instruction, got:\n%s", body)
	}
	if !strings.Contains(body, "0600") {
		t.Errorf("file-secret path: should mention mode 0600, got:\n%s", body)
	}
	if strings.Contains(body, "export CLICKHOUSE_PASSWORD") {
		t.Errorf("file-secret path: should NOT tell the user to export CLICKHOUSE_PASSWORD, got:\n%s", body)
	}
}

// TestWriteWizardNextSteps_PasswordFileRemoteDeploy pins the step-6 remote
// deploy block for the file-based path: when CHPasswordFile is set AND the
// output path is non-default (so step 6 fires), the `install -f` command must
// pass CLICKHOUSE_PASSWORD at install time — install.sh writes it to the
// password_file path, since the generated unit ships no EnvironmentFile. The
// old env-only phrasing ("CLICKHOUSE_PASSWORD matches it" with no password on
// the remote command) is wrong for this path.
func TestWriteWizardNextSteps_PasswordFileRemoteDeploy(t *testing.T) {
	var out bytes.Buffer
	writeWizardNextSteps(&out, wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
		CHPasswordFile: "/etc/click-dog/.secret",
	}, "/tmp/cd-demo.yaml")
	body := out.String()
	// Step 6 must fire for a non-default output path.
	if !strings.Contains(body, "install.sh install -f") {
		t.Fatalf("expected the step-6 install -f handoff to fire for a non-default path, got:\n%s", body)
	}
	// The remote install -f command must carry the password so install.sh can
	// write the 0600 secret file the YAML points at. It reads the password
	// into the environment and passes it through sudo, as docs/install.md
	// does, never as a CLICKHOUSE_PASSWORD=... prefix on the command line.
	// The install command shares the read's line: pasted on a line of its
	// own, a shell without bracketed paste would hand it to read as the
	// password.
	for _, want := range []string{
		" HOST:/tmp/ && ssh -t HOST\n",
		"       IFS= read -rs CLICKHOUSE_PASSWORD && export CLICKHOUSE_PASSWORD && sudo --preserve-env=CLICKHOUSE_PASSWORD bash /tmp/install.sh install -f /tmp/cd-demo.yaml --systemd\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("file-secret remote deploy: missing %q, got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "sudo CLICKHOUSE_PASSWORD=") {
		t.Errorf("file-secret remote deploy: the password must not be a command-line prefix, got:\n%s", body)
	}
	// And it should name the password_file the secret lands in.
	if !strings.Contains(body, "reads the password from /etc/click-dog/.secret") {
		t.Errorf("file-secret remote deploy: should reference the password_file path, got:\n%s", body)
	}
	// The env-only phrasing must not appear on this path.
	if strings.Contains(body, "CLICKHOUSE_PASSWORD matches it") {
		t.Errorf("file-secret remote deploy: stale env-only phrasing should be gone, got:\n%s", body)
	}
}

// TestWriteWizardNextSteps_RemoteDeployHoldsBackWhatCannotInstall pins the
// remote step for a YAML install.sh cannot install under systemd as written:
// one that reads the password from CLICKHOUSE_PASSWORD, or the Splunk HEC
// token from SPLUNK_HEC_TOKEN, neither of which the unit sets. Neither gets
// install commands. The password case gets the init command that fixes it.
func TestWriteWizardNextSteps_RemoteDeployHoldsBackWhatCannotInstall(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers wizardAnswers
		want    []string
	}{
		{
			name:    "password from the environment",
			answers: wizardAnswers{},
			want: []string{
				"reads the password from CLICKHOUSE_PASSWORD",
				"click-dog init --wizard --ch-password-file /etc/click-dog/.secret --output /tmp/cd-demo.yaml --force",
			},
		},
		{
			name:    "Splunk HEC token from the environment",
			answers: wizardAnswers{CHPasswordFile: installerSecretFile, SplunkHECEnabled: true},
			want:    []string{"reads the Splunk HEC token from SPLUNK_HEC_TOKEN", "token_file"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.answers
			a.CHHost, a.CHPort, a.OTELCollector, a.OTELService = "ch", 9000, "otel:4317", "click-dog-monitor"
			var out bytes.Buffer
			writeWizardNextSteps(&out, a, "/tmp/cd-demo.yaml")
			body := out.String()
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q, got:\n%s", want, body)
				}
			}
			for _, unwanted := range []string{"scp ", "ssh ", "curl ", "bash /tmp/install.sh"} {
				if strings.Contains(body, unwanted) {
					t.Errorf("printed an install command (%q) that cannot work for this YAML, got:\n%s", unwanted, body)
				}
			}
		})
	}
}

// TestWriteWizardNextSteps_OtherPasswordFileMustBeOnTheHost pins the remote
// step for a YAML that reads its password from a file other than the one
// install.sh writes: install.sh still installs it when the host has that
// file, so the commands appear, after a note naming both paths and the init
// command that switches to install.sh's file.
func TestWriteWizardNextSteps_OtherPasswordFileMustBeOnTheHost(t *testing.T) {
	var out bytes.Buffer
	writeWizardNextSteps(&out, wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
		CHPasswordFile: "/srv/secrets/ch",
	}, "/tmp/cd-demo.yaml")
	body := out.String()
	for _, want := range []string{
		"install.sh writes the password to /etc/click-dog/.secret, but the YAML reads",
		"/srv/secrets/ch, so the host must already have that file",
		"click-dog init --wizard --ch-password-file /etc/click-dog/.secret --output /tmp/cd-demo.yaml --force",
		"sudo --preserve-env=CLICKHOUSE_PASSWORD bash /tmp/install.sh install -f /tmp/cd-demo.yaml --systemd",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q, got:\n%s", want, body)
		}
	}
}

// TestWriteWizardNextSteps_CACertMustBeOnTheHost pins the remote step's note
// that the collector CA certificate, read when the config loads, has to be
// on the host too: the step copies only the YAML.
func TestWriteWizardNextSteps_CACertMustBeOnTheHost(t *testing.T) {
	var out bytes.Buffer
	writeWizardNextSteps(&out, wizardAnswers{
		CHHost: "ch", CHPort: 9000,
		OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
		CHPasswordFile: installerSecretFile, OTELCACert: "/home/op/ca.pem",
	}, "/tmp/cd-demo.yaml")
	body := out.String()
	if !strings.Contains(body, "reads the collector CA certificate at /home/op/ca.pem when it") {
		t.Errorf("the remote step should say the CA certificate must be on the host, got:\n%s", body)
	}
}

// TestWriteWizardNextSteps_DefaultPathHidesRemoteStep pins that a YAML
// written to a path click-dog finds on its own gets no remote step, whatever
// its password source.
func TestWriteWizardNextSteps_DefaultPathHidesRemoteStep(t *testing.T) {
	for _, passwordFile := range []string{"", installerSecretFile} {
		var out bytes.Buffer
		writeWizardNextSteps(&out, wizardAnswers{
			CHHost: "ch", CHPort: 9000,
			OTELCollector: "otel:4317", OTELService: "click-dog-monitor",
			CHPasswordFile: passwordFile,
		}, "click-dog.yaml")
		if body := out.String(); strings.Contains(body, "6. Or deploy") {
			t.Errorf("password file %q: a default output path should hide the remote step, got:\n%s", passwordFile, body)
		}
	}
}

// TestWizard_OTELCACertPrompt covers the CA question that follows a TLS yes:
// a typed path is rendered as exporters.otel[0].ca_cert, and answering no to
// TLS neither asks nor keeps a CA (a ca_cert beside secure: false fails
// validation).
func TestWizard_OTELCACertPrompt(t *testing.T) {
	walk := func(otelTLS, ca string, seed wizardAnswers) (wizardAnswers, string) {
		inputs := []string{
			"",      // profile
			"",      // CH host
			"",      // CH TLS
			"",      // CH port
			"",      // collector
			"",      // service
			otelTLS, // OTEL TLS
		}
		if ca != "-" {
			inputs = append(inputs, ca)
		}
		inputs = append(inputs,
			"n",       // Splunk HEC
			"sidecar", // topology
			"n",       // HA
		)
		in := strings.NewReader(strings.Join(inputs, "\n") + "\n")
		var out, errOut bytes.Buffer
		got, inputErr := runWizard(in, &out, &errOut, seed)
		if inputErr != nil {
			t.Fatalf("unexpected EOF; out=%q err=%q", out.String(), errOut.String())
		}
		return got, out.String()
	}

	got, prompts := walk("y", "/etc/click-dog/tls/ca.pem", defaultWizardAnswers())
	if got.OTELSecure == nil || !*got.OTELSecure || got.OTELCACert != "/etc/click-dog/tls/ca.pem" {
		t.Errorf("TLS yes + CA path: got secure=%v ca=%q", got.OTELSecure, got.OTELCACert)
	}
	if !strings.Contains(prompts, "CA certificate file for the collector (blank = system trust store): ") {
		t.Errorf("CA prompt should show no empty [] default; got prompts:\n%s", prompts)
	}
	rendered := renderWizardYAML(got)
	if !strings.Contains(rendered, "      secure: true\n      ca_cert: /etc/click-dog/tls/ca.pem\n") {
		t.Errorf("rendered YAML lacks secure + ca_cert under exporters.otel:\n%s", rendered)
	}

	// A relative answer is rendered absolute: click-dog opens ca_cert against
	// its own working directory, / under systemd.
	got, _ = walk("y", "certs/ca.pem", defaultWizardAnswers())
	if want, _ := filepath.Abs("certs/ca.pem"); got.OTELCACert != want {
		t.Errorf("relative CA answer: got %q, want %q", got.OTELCACert, want)
	}

	seeded := defaultWizardAnswers()
	seeded.OTELCACert = "/seeded/ca.pem"
	got, _ = walk("", "", seeded)
	if got.OTELCACert != "/seeded/ca.pem" {
		t.Errorf("Enter should keep the seeded CA, got %q", got.OTELCACert)
	}

	// "-" tells walk the CA question must not be asked: the next answer
	// ("n") is then Splunk's, not a CA path.
	got, prompts = walk("n", "-", seeded)
	if got.OTELSecure == nil || *got.OTELSecure || got.OTELCACert != "" {
		t.Errorf("TLS no should drop the CA: got secure=%v ca=%q", got.OTELSecure, got.OTELCACert)
	}
	if strings.Contains(prompts, "CA certificate file") {
		t.Errorf("CA question asked although TLS is off:\n%s", prompts)
	}
	if strings.Contains(renderWizardYAML(got), "ca_cert") {
		t.Error("plaintext render must not carry ca_cert")
	}
}

// TestRunInitWizard_OTELCACertFlagSeeds pins that --otel-ca-cert pre-fills the
// wizard: TLS defaults to yes and the CA question defaults to the flag value.
func TestRunInitWizard_OTELCACertFlagSeeds(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	output := filepath.Join(dir, "c.yaml")
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	_ = fs.String("otel-ca-cert", "", "")
	if err := fs.Parse([]string{"--otel-ca-cert", caPath}); err != nil {
		t.Fatal(err)
	}
	// Enter through every question; HA "n" keeps Keeper hosts empty.
	in := strings.NewReader(strings.Repeat("\n", 12))
	var out bytes.Buffer
	if code := runInitWizard(in, &out, io.Discard, fs, "localhost", 9000, false, "default", "", "localhost:4317", "click-dog-monitor", nil, "", "", "production", output, false); code != 0 {
		t.Fatalf("runInitWizard exit %d; out:\n%s", code, out.String())
	}
	body, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "      secure: true\n      ca_cert: "+caPath+"\n") {
		t.Errorf("seeded CA not rendered:\n%s", body)
	}
	if !strings.Contains(out.String(), "via TLS (explicit), CA "+caPath+" — ") {
		t.Errorf("summary should name the CA; got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "place the collector CA certificate at "+caPath) {
		t.Errorf("next steps should say where the CA goes; got:\n%s", out.String())
	}
}

func boolPtr(v bool) *bool { return &v }
