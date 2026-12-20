package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/coltconsulting/click-dog/internal/config"
	"gopkg.in/yaml.v3"
)

// runInitWizard is the --wizard entry point called from runInit. It collects
// answers (seeding defaults from any flags the user passed) and writes the
// rendered YAML to outputPath. Refuses to overwrite an existing file unless
// force is set, matching runInit's non-wizard contract. Returns the process
// exit code (0 on success) so the caller (runInit) returns it directly.
//
// The long parameter list mirrors runInit's flag set so the wizard can seed
// its prompts from any flag the user supplied. Empty / zero values fall
// back to defaultWizardAnswers; non-zero values override.
func runInitWizard(in io.Reader, out, errOut io.Writer, fs *flag.FlagSet, chHost string, chPort int, chSecure bool, chUser, chPasswordFile, collector, service string, otelSecure *bool, splunkHEC, haKeeper, profile, outputPath string, force bool) int {
	// Fail-fast on a pre-existing file before any prompts run. Without this
	// the user answered all nine wizard questions, then learnt the output
	// path was taken — every typed answer thrown away. Walk this check up
	// here so the refusal arrives before the keystrokes.
	replacedExisting := false
	if _, err := os.Stat(outputPath); err == nil {
		if !force {
			_, _ = fmt.Fprintf(errOut, "Error: %s already exists (use --force to overwrite)\n", outputPath)
			return 1
		}
		replacedExisting = true
	}

	// Reject an invalid --profile flag value before the wizard treats it as
	// a seeded default. promptProfile only validates new user input, so an
	// invalid flag value would be displayed as "[ludicrous]:" and silently
	// stick if the user pressed Enter. runInit's non-wizard path makes the
	// same guarantee; mirror its error wording so a shell-level typo
	// produces the same diagnostic regardless of branch.
	if !isValidProfile(profile) {
		_, _ = fmt.Fprintf(errOut, "Error: unknown profile %q; valid: %s\n", profile, strings.Join(profileNames(), ", "))
		return 1
	}

	defaults := defaultWizardAnswers()
	// Seed the wizard from any value/control flag the user supplied. Each
	// non-default flag value overrides the wizard's built-in default so a
	// power-user can pre-fill answers without losing the option to change
	// them at the prompt.
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "ch-host":
			defaults.CHHost = chHost
		case "ch-port":
			defaults.CHPort = chPort
		case "ch-secure":
			defaults.CHSecure = chSecure
		case "ch-user":
			defaults.CHUser = chUser
		case "collector":
			defaults.OTELCollector = collector
		case "service":
			defaults.OTELService = service
		case "otel-secure":
			defaults.OTELSecure = otelSecure
		case "otel-ca-cert":
			// Read from the flag itself so the long positional parameter
			// list above doesn't grow; a CA path implies TLS.
			if ca := f.Value.String(); ca != "" {
				defaults.OTELCACert = absCACertPath(ca)
			}
		case "splunk-hec-endpoint":
			if splunkHEC != "" {
				defaults.SplunkHECEnabled = true
				defaults.SplunkEndpoint = splunkHEC
			}
		case "ha-keeper":
			if haKeeper != "" {
				defaults.KeeperHosts = splitAndTrim(haKeeper)
			}
		case "profile":
			defaults.Profile = profile
		}
	})

	a, inputErr := runWizard(in, out, errOut, defaults)
	// EOF mid-wizard means stdin closed before the user finished answering.
	// Without this check, the wizard would happily write a config full of
	// silent defaults for the unanswered tail (e.g. localhost:9181 Keeper
	// hosts the user never picked). Refuse the write and exit non-zero so
	// the user re-runs with the full input. An over-long line stops the
	// wizard the same way.
	if inputErr != nil {
		_, _ = fmt.Fprintf(errOut, "Error: %v; not writing %s\n", inputErr, outputPath)
		return 1
	}
	// The wizard doesn't prompt for the secret file path (it's an install.sh /
	// power-user concern, not one of the nine interactive questions); seed it
	// straight from the --ch-password-file flag so renderWizardYAML emits
	// clickhouse.password_file instead of password: ${CLICKHOUSE_PASSWORD}.
	a.CHPasswordFile = chPasswordFile
	if msg := config.OTLPCollectorAddressError(a.OTELCollector); msg != "" {
		_, _ = fmt.Fprintf(errOut, "Error: %s; not writing %s\n", msg, outputPath)
		return 1
	}
	content := renderWizardYAML(a)

	// See cmd_init.go's write: the wizard's replace path has the same contract,
	// so it takes the same mode-reasserting write rather than os.WriteFile.
	if err := writePrivateFile(outputPath, []byte(content), 0600); err != nil {
		_, _ = fmt.Fprintf(errOut, "Error writing config: %v\n", err)
		return 1
	}

	suffix := ""
	if replacedExisting {
		suffix = " — existing file replaced"
	}
	_, _ = fmt.Fprintf(out, "Wrote %s (wizard, profile: %s%s)\n", outputPath, a.Profile, suffix)
	writeWizardSummary(out, a)
	writeWizardNextSteps(out, a, outputPath)
	return 0
}

// writeWizardSummary echoes the captured choices back. Nine prompts is enough
// that a typo on question two has scrolled off-screen by the time the wizard
// exits — re-printing the resolved values lets the user sanity-check before
// running anything.
func writeWizardSummary(out io.Writer, a wizardAnswers) {
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Configured:")
	chTLS := ""
	if a.CHSecure {
		chTLS = " (TLS)"
	}
	_, _ = fmt.Fprintf(out, "  ClickHouse  %s:%d%s as %s\n", a.CHHost, a.CHPort, chTLS, resolveCHUser(a.Profile, a.CHUser))
	otelTransport := a.otelTransportSummary()
	if a.OTELCACert != "" {
		otelTransport += ", CA " + a.OTELCACert
	}
	_, _ = fmt.Fprintf(out, "  OTEL        %s via %s — service %q\n", a.OTELCollector, otelTransport, a.OTELService)
	if a.SplunkHECEnabled {
		_, _ = fmt.Fprintf(out, "  Splunk HEC  %s\n", a.SplunkEndpoint)
	}
	topology := "sidecar — deploy once per ClickHouse node"
	if a.UseClusterQueries {
		topology = fmt.Sprintf("cluster %q — one replica per shard, leader-gated", a.Cluster)
	}
	_, _ = fmt.Fprintf(out, "  Topology    %s\n", topology)
	if len(a.KeeperHosts) > 0 {
		_, _ = fmt.Fprintf(out, "  HA          leader election — keeper %s\n", strings.Join(a.KeeperHosts, ","))
	}
}

// installerSecretFile is where install.sh writes the ClickHouse password
// (SECRET_FILE there). A YAML that reads its password from any other path
// needs that file on the host already.
const installerSecretFile = "/etc/click-dog/.secret"

// writeWizardNextSteps prints a copy-paste-friendly checklist for what to do
// with the freshly written config. --config is omitted from the suggested
// commands only for the canonical system install location, which
// ResolveConfigPath tries first. The bare relative default is passed as
// ./click-dog.yaml: --config click-dog.yaml counts as no --config, so it
// would read /etc/click-dog/click-dog.yaml first when that exists.
func writeWizardNextSteps(out io.Writer, a wizardAnswers, outputPath string) {
	clean := filepath.Clean(outputPath)
	cfgFlag := " --config " + outputPath
	switch clean {
	case config.DefaultConfigPath:
		cfgFlag = ""
	case config.DefaultConfigFlag:
		cfgFlag = " --config ./" + config.DefaultConfigFlag
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Next steps:")
	_, _ = fmt.Fprintln(out, "  1. Set credentials:")
	var envSecrets, envSecretWords []string
	if a.CHPasswordFile != "" {
		// File-based secret: the config reads the password from this path, so
		// there's nothing to export — write the raw secret to the file (0600)
		// instead. Mirrors install.sh, which provisions this file for the unit.
		_, _ = fmt.Fprintf(out, "       write the ClickHouse password to %s (mode 0600)\n", a.CHPasswordFile)
	} else {
		envSecrets = append(envSecrets, "CLICKHOUSE_PASSWORD")
		envSecretWords = append(envSecretWords, "the ClickHouse password and Enter")
	}
	if a.SplunkHECEnabled {
		envSecrets = append(envSecrets, "SPLUNK_HEC_TOKEN")
		envSecretWords = append(envSecretWords, "the Splunk HEC token and Enter")
	}
	if len(envSecrets) > 0 {
		// read -rs keeps each secret off the screen and out of shell
		// history, which `export NAME=secret` would put in both; IFS= keeps
		// blanks at either end of it. One line reads them all: a shell
		// without bracketed paste runs pasted lines one at a time, so a read
		// would take a second pasted line as its secret.
		reads := make([]string, len(envSecrets))
		for i, name := range envSecrets {
			reads[i] = "IFS= read -rs " + name
		}
		_, _ = fmt.Fprintf(out, "       read waits for %s, and shows nothing:\n", strings.Join(envSecretWords, ", then "))
		_, _ = fmt.Fprintf(out, "       %s && export %s\n", strings.Join(reads, " && "), strings.Join(envSecrets, " "))
	}
	if a.OTELCACert != "" {
		_, _ = fmt.Fprintf(out, "       place the collector CA certificate at %s\n", a.OTELCACert)
	}
	_, _ = fmt.Fprintln(out, "  2. Validate config and connectivity:")
	_, _ = fmt.Fprintf(out, "       click-dog check%s\n", cfgFlag)
	_, _ = fmt.Fprintln(out, "  3. Test exporter delivery:")
	_, _ = fmt.Fprintf(out, "       click-dog test export%s\n", cfgFlag)
	_, _ = fmt.Fprintln(out, "  4. Test native ClickHouse trace propagation:")
	_, _ = fmt.Fprintf(out, "       click-dog test tracing%s\n", cfgFlag)
	_, _ = fmt.Fprintln(out, "  5. Start scheduled monitoring:")
	_, _ = fmt.Fprintf(out, "       click-dog%s\n", cfgFlag)

	// Step 6 only when the user wrote somewhere other than the two paths
	// the binary already searches by default — that's the signal they're
	// rendering locally to deploy elsewhere. Suppressing it for the
	// canonical paths keeps the next-steps short for the "just run it here"
	// flow.
	if clean != config.DefaultConfigFlag && clean != config.DefaultConfigPath {
		base := filepath.Base(outputPath)
		_, _ = fmt.Fprintln(out, "  6. Or deploy to a remote Linux host with systemd.")
		rerun := fmt.Sprintf("click-dog init --wizard --ch-password-file %s --output %s --force", installerSecretFile, outputPath)
		switch {
		case a.CHPasswordFile == "":
			// password: ${CLICKHOUSE_PASSWORD} never reaches a systemd
			// service: the unit sets no environment.
			_, _ = fmt.Fprintln(out, "     This YAML reads the password from CLICKHOUSE_PASSWORD, which the")
			_, _ = fmt.Fprintln(out, "     systemd unit never sets. For install.sh, write it again with the")
			_, _ = fmt.Fprintln(out, "     password file install.sh fills in:")
			_, _ = fmt.Fprintf(out, "       %s\n", rerun)
		case a.SplunkHECEnabled:
			// token: ${SPLUNK_HEC_TOKEN} fails install.sh's validate step,
			// and the service would never see it either. init has no
			// token-file option, so there are no commands to give.
			_, _ = fmt.Fprintln(out, "     This YAML reads the Splunk HEC token from SPLUNK_HEC_TOKEN, which the")
			_, _ = fmt.Fprintln(out, "     systemd unit never sets, so install.sh cannot install it as written.")
			_, _ = fmt.Fprintln(out, "     Switch the exporter to token_file first (Splunk HEC page in the docs).")
		default:
			_, _ = fmt.Fprintln(out, "     Copy the YAML, then download the current installer on the target.")
			_, _ = fmt.Fprintln(out, "     It always checks the release archive SHA-256; with cosign installed it")
			_, _ = fmt.Fprintln(out, "     also authenticates the signed manifest. Cosign is recommended, not required.")
			// The systemd unit ships no EnvironmentFile, so the password
			// reaches the service only through a file. install.sh writes
			// one, from CLICKHOUSE_PASSWORD; read on the host, the password
			// never lands on a command line.
			if a.CHPasswordFile == installerSecretFile {
				_, _ = fmt.Fprintf(out, "     The YAML reads the password from %s, which install.sh writes\n", a.CHPasswordFile)
				_, _ = fmt.Fprintln(out, "     (mode 0600) from CLICKHOUSE_PASSWORD.")
			} else {
				_, _ = fmt.Fprintf(out, "     install.sh writes the password to %s, but the YAML reads\n", installerSecretFile)
				_, _ = fmt.Fprintf(out, "     %s, so the host must already have that file, readable by\n", a.CHPasswordFile)
				_, _ = fmt.Fprintln(out, "     the click-dog user. To use the file install.sh writes instead:")
				_, _ = fmt.Fprintf(out, "       %s\n", rerun)
			}
			_, _ = fmt.Fprintln(out, "     The ClickHouse user named in the YAML must already exist with that password.")
			if a.OTELCACert != "" {
				_, _ = fmt.Fprintf(out, "     The config reads the collector CA certificate at %s when it\n", a.OTELCACert)
				_, _ = fmt.Fprintln(out, "     loads, so place it on the host before installing.")
			}
			// One line: scp asking to trust the host or for a password would
			// discard a pasted ssh line, which would never run.
			_, _ = fmt.Fprintf(out, "       scp %s HOST:/tmp/ && ssh -t HOST\n", outputPath)
			_, _ = fmt.Fprintln(out, "     Then, on the host, read the password into the environment rather than")
			_, _ = fmt.Fprintln(out, "     type it after CLICKHOUSE_PASSWORD= on the command line, where process")
			_, _ = fmt.Fprintln(out, "     listings show it and shell history records it. read waits for the")
			_, _ = fmt.Fprintln(out, "     password and Enter, and shows nothing:")
			_, _ = fmt.Fprintln(out, "       curl -fsSL https://github.com/coltconsulting/click-dog/releases/latest/download/install.sh -o /tmp/install.sh")
			// One line: pasted on its own line after the read, the install
			// command would become the password in a shell without
			// bracketed paste.
			_, _ = fmt.Fprintf(out, "       IFS= read -rs CLICKHOUSE_PASSWORD && export CLICKHOUSE_PASSWORD && sudo --preserve-env=CLICKHOUSE_PASSWORD bash /tmp/install.sh install -f /tmp/%s --systemd\n", base)
		}
	}
}

// wizardAnswers captures the user's responses from runWizard. Defaults live
// in defaultWizardAnswers; renderWizardYAML treats the populated struct as
// the source of truth and does not consult package globals.
//
// CHUser is exposed only as a `--ch-user` flag on `click-dog init`; the
// interactive prompts (short + wizard) do not ask for it. Empty means "the
// profile's default" (see resolveCHUser): the dedicated read-only monitoring
// user that install.sh, the Ansible playbook, and `deploy` all provision,
// except for minimal, which keeps the driver's `default` user for a quick
// evaluation.
type wizardAnswers struct {
	Profile       string
	CHHost        string
	CHPort        int
	CHSecure      bool
	CHUser        string
	OTELCollector string
	OTELService   string
	// OTELSecure is exporters.otel[0].secure as chosen; nil leaves it to the
	// automatic rule (plaintext only for a loopback collector). The renderer
	// still writes secure for a remote collector; see otelSecureToRender.
	OTELSecure       *bool
	SplunkHECEnabled bool
	SplunkEndpoint   string
	// KeeperHosts are the ClickHouse Keeper endpoints. Their presence is what
	// turns on leader election — there is no separate HA toggle.
	KeeperHosts []string
	// UseClusterQueries selects cluster mode: this instance reads one replica
	// per shard via cluster(...) and is leader-gated. False is the sidecar
	// topology (one reader per node, the default). Cluster mode implies a
	// Keeper-coordinated election, so it also collects KeeperHosts.
	UseClusterQueries bool
	// Cluster is the ClickHouse cluster name interpolated into cluster('name', …);
	// only meaningful (and only emitted) when UseClusterQueries is true.
	Cluster string
	// CHPasswordFile, when set, makes the renderer emit
	// `clickhouse.password_file: <path>` instead of the default
	// `password: ${CLICKHOUSE_PASSWORD}`. install.sh uses this so the systemd
	// service reads the secret from a 0600 file rather than its environment.
	CHPasswordFile string
	// OTELCACert is the CA certificate path rendered as
	// exporters.otel[0].ca_cert. Empty means the system trust store. A CA
	// implies TLS, so the renderer writes secure: true beside it; install.sh
	// uses it for a pinned or operator-supplied collector CA.
	OTELCACert string
}

// defaultWizardAnswers returns the baseline the wizard prompts against. The
// values mirror the non-interactive `click-dog init` defaults so a user who
// presses Enter through the entire wizard ends up with the same config as
// `click-dog init` with no flags.
func defaultWizardAnswers() wizardAnswers {
	return wizardAnswers{
		Profile:       "production",
		CHHost:        "localhost",
		CHPort:        9000,
		OTELCollector: "localhost:4317",
		OTELService:   "click-dog-monitor",
	}
}

// defaultMonitorUser is the read-only ClickHouse user every installer path
// documents and provisions (install.sh, the Ansible playbook, `deploy`).
const defaultMonitorUser = "click_dog_monitor"

// resolveCHUser returns the explicit --ch-user value, or the profile's
// default when none was given. Only the renderer and the wizard summary call
// it, so the answers keep "unset" until the wizard's profile choice is final.
func resolveCHUser(profile, user string) string {
	if user != "" {
		return user
	}
	if profile == "minimal" {
		return "default"
	}
	return defaultMonitorUser
}

// wizPrompter wraps a bufio.Reader and tracks whether input stopped early.
// runWizard surfaces that back to the caller (via its error return) so a
// truncated stdin doesn't silently produce a config file using defaults for
// every unanswered prompt.
type wizPrompter struct {
	r *bufio.Reader
	// sawEOF is set when input ends or a line is too long. Every prompt loop
	// stops on it, so an over-long line ends the wizard like a closed stdin:
	// the rest of that line cannot be skipped when it never ends.
	sawEOF bool
	// lineTooLong is set when a line exceeded maxPromptLineBytes.
	lineTooLong bool
}

// readLine reads one line, trimmed. Mirrors the package-level readLine's
// "EOF or read error with no buffered data → return empty" contract so
// existing tests that drain stdin cleanly still work; the difference is
// that sawEOF flips on the first such read so the caller can refuse to
// commit results. A line over maxPromptLineBytes returns "" and stops input.
func (w *wizPrompter) readLine() string {
	if w.lineTooLong {
		// Later prompts still call readLine; reading on would only consume
		// another bound's worth of the same endless line.
		return ""
	}
	line, err := readPromptLine(w.r)
	if errors.Is(err, errPromptLineTooLong) {
		w.sawEOF = true
		w.lineTooLong = true
		return ""
	}
	if err != nil {
		w.sawEOF = true
		if line == "" {
			return ""
		}
	}
	return strings.TrimSpace(line)
}

// err explains why input stopped early, or returns nil when it did not.
func (w *wizPrompter) err() error {
	switch {
	case w.lineTooLong:
		return errPromptLineTooLong
	case w.sawEOF:
		return errWizardStdinClosed
	}
	return nil
}

// errWizardStdinClosed reports that stdin ended before the wizard finished.
var errWizardStdinClosed = errors.New("stdin closed before all wizard questions were answered")

// runWizard executes the interactive configurator. The caller passes in the
// starting defaults (typically defaultWizardAnswers overlaid with any flags
// the user supplied) and gets back the populated struct plus an error when
// input stopped mid-wizard: stdin closed or a line was too long.
// runInitWizard treats an error as "don't write the file".
//
// Empty input keeps the default. Invalid yes/no, profile, or port responses
// re-prompt rather than exit — eight earlier answers shouldn't be wiped by a
// typo on question nine.
func runWizard(in io.Reader, out, errOut io.Writer, a wizardAnswers) (wizardAnswers, error) {
	w := &wizPrompter{r: bufio.NewReader(in)}

	_, _ = fmt.Fprintln(out, "click-dog configurator — answer a few questions to generate a starter config.")
	_, _ = fmt.Fprintln(out, "Press Enter at any prompt to accept the [default] in brackets.")
	_, _ = fmt.Fprintln(out)

	a.Profile = promptProfile(w, out, errOut, a.Profile)
	a.CHHost = promptString(w, out, "ClickHouse host", a.CHHost)
	a.CHSecure = promptYesNo(w, out, errOut, "Use TLS to connect to ClickHouse?", a.CHSecure)
	// Default port follows the TLS choice so the common case (TLS on the
	// native protocol = port 9440) doesn't require a manual override.
	defaultPort := a.CHPort
	if a.CHSecure && defaultPort == 9000 {
		defaultPort = 9440
	}
	// Bounds mirror the LoadConfig validator (`clickhouse.port must be
	// between 0 and 65535`) but with a min of 1: a port of 0 is structurally
	// valid in the YAML but unusable for a TCP client. Catching out-of-range
	// at the prompt prevents a "wizard succeeded, click-dog won't start"
	// gap.
	a.CHPort = promptInt(w, out, errOut, "ClickHouse port", defaultPort, 1, 65535)
	a.OTELCollector = promptString(w, out, "OTEL collector address", a.OTELCollector)
	a.OTELService = promptString(w, out, "Service name for exported spans", a.OTELService)
	// The default answer is the automatic choice for the address just
	// entered (or a seeded --otel-secure). Accepting the automatic default
	// keeps the transport automatic; only a different answer is pinned.
	automatic, _ := config.ResolveOTLPTransport(a.OTELCollector, nil, a.OTELCACert != "")
	def := automatic
	if a.OTELSecure != nil {
		def = *a.OTELSecure
	}
	useTLS := promptYesNo(w, out, errOut, "Use TLS for the OTEL collector connection?", def)
	if a.OTELSecure != nil || useTLS != automatic {
		a.OTELSecure = &useTLS
	}
	if useTLS {
		a.OTELCACert = absCACertPath(promptOptionalString(w, out, "CA certificate file for the collector (blank = system trust store)", a.OTELCACert))
	} else {
		a.OTELCACert = ""
	}
	a.SplunkHECEnabled = promptYesNo(w, out, errOut, "Also export to Splunk HEC?", a.SplunkHECEnabled)
	if a.SplunkHECEnabled {
		ep := a.SplunkEndpoint
		if ep == "" {
			ep = "https://splunk:8088"
		}
		a.SplunkEndpoint = promptString(w, out, "Splunk HEC endpoint", ep)
	}
	// Deployment topology. sidecar (default) reads this node's local span log
	// and is deployed once per node; cluster reads one replica per shard via
	// cluster(...) and is always leader-gated — so it implies a
	// Keeper-coordinated election rather than a separate HA toggle.
	a.UseClusterQueries = promptTopology(w, out, errOut, a.UseClusterQueries)
	if a.UseClusterQueries {
		def := a.Cluster
		if def == "" {
			def = "main"
		}
		a.Cluster = promptString(w, out, "ClickHouse cluster name", def)
		// Cluster mode is always leader-gated: collect Keeper hosts. Their
		// presence is what enables election — there is no separate HA toggle.
		a.KeeperHosts = promptKeeperHosts(w, out, errOut, a.KeeperHosts)
	} else {
		// Sidecar may still opt into Keeper-coordinated leadership (for /clusterz
		// + flush coordination); the export gate is a no-op there. Election is
		// driven by the presence of Keeper hosts, so a "no" leaves hosts empty.
		if promptYesNo(w, out, errOut, "Enable leader election via ClickHouse Keeper?", len(a.KeeperHosts) > 0) {
			a.KeeperHosts = promptKeeperHosts(w, out, errOut, a.KeeperHosts)
		} else {
			a.KeeperHosts = nil
		}
	}
	return a, w.err()
}

// promptTopology asks for the deployment topology: sidecar (one reader per node,
// the default) or cluster (one leader-gated reader via cluster(...)). The span
// log is node-local and cluster() reads one replica per shard, so cluster mode
// covers a replicated cluster only partially unless clickhouse.cluster names a
// definition in which every node is its own shard; the prompt says so briefly.
// Returns true for cluster. Re-prompts on an unrecognized answer; bails on EOF
// so a truncated stdin keeps the current default.
func promptTopology(w *wizPrompter, out, errOut io.Writer, current bool) bool {
	def := "sidecar"
	if current {
		def = "cluster"
	}
	for {
		_, _ = fmt.Fprintf(out, "Deployment topology (sidecar/cluster; cluster reads one replica per shard) [%s]: ", def)
		switch strings.ToLower(w.readLine()) {
		case "":
			return current
		case "sidecar":
			return false
		case "cluster":
			return true
		default:
			_, _ = fmt.Fprintln(errOut, "please answer sidecar or cluster")
			if w.sawEOF {
				return current
			}
		}
	}
}

// promptKeeperHosts prompts for the comma-separated Keeper host list, re-prompting
// until at least one host is given. Hosts presence is what enables election, so
// an empty list here would silently leave a cluster instance ungated; collecting
// at least one keeps the freshly written config coherent. Empty input accepts the
// default (promptString's contract); a value that parses to zero hosts (", , ,")
// re-prompts. Bails on EOF, returning the prior list, so a truncated stdin doesn't
// spin forever on no input.
func promptKeeperHosts(w *wizPrompter, out, errOut io.Writer, current []string) []string {
	def := "localhost:9181"
	if len(current) > 0 {
		def = strings.Join(current, ",")
	}
	for {
		hosts := splitAndTrim(promptString(w, out, "Keeper hosts (comma-separated)", def))
		if len(hosts) > 0 {
			return hosts
		}
		if w.sawEOF {
			return current
		}
		_, _ = fmt.Fprintln(errOut, "at least one Keeper host is required")
	}
}

// promptProfile is the profile prompt with a re-prompt loop. Mirrors the
// behavior of the simple promptInteractive's trailing profile loop so a bad
// answer doesn't kick the user out of the wizard. Bails on EOF so a
// truncated stdin doesn't spin the re-prompt loop forever.
func promptProfile(w *wizPrompter, out, errOut io.Writer, current string) string {
	names := profileNames()
	for {
		_, _ = fmt.Fprintf(out, "Profile (%s) [%s]: ", strings.Join(names, "/"), current)
		line := w.readLine()
		if line == "" {
			return current
		}
		if isValidProfile(line) {
			return line
		}
		_, _ = fmt.Fprintf(errOut, "unknown profile %q; valid: %s\n", line, strings.Join(names, ", "))
		if w.sawEOF {
			return current
		}
	}
}

// absCACertPath makes a CA certificate path absolute against the current
// directory. click-dog opens ca_cert relative to its own working directory,
// which is / under systemd, so a relative path that validates from the
// operator's shell would not be found by the service.
func absCACertPath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// promptOptionalString is promptString for a value whose default may be empty:
// the brackets are dropped rather than shown as "[]".
func promptOptionalString(w *wizPrompter, out io.Writer, label, def string) string {
	if def == "" {
		_, _ = fmt.Fprintf(out, "%s: ", label)
		return w.readLine()
	}
	return promptString(w, out, label, def)
}

func promptString(w *wizPrompter, out io.Writer, label, def string) string {
	_, _ = fmt.Fprintf(out, "%s [%s]: ", label, def)
	if line := w.readLine(); line != "" {
		return line
	}
	return def
}

// promptInt prompts for an integer in the inclusive [min, max] range.
// Bounding here rather than only on the lower side catches values that
// LoadConfig would reject later — e.g. a typed `99999` for a port would
// write a config that then fails `clickhouse.port must be between 0 and
// 65535` on next start. Empty input keeps the default; out-of-range or
// non-numeric input re-prompts. The error message names the legal range
// so the user can self-correct without consulting docs.
func promptInt(w *wizPrompter, out, errOut io.Writer, label string, def, minVal, maxVal int) int {
	for {
		_, _ = fmt.Fprintf(out, "%s [%d]: ", label, def)
		line := w.readLine()
		if line == "" {
			return def
		}
		n, err := strconv.Atoi(line)
		if err != nil || n < minVal || n > maxVal {
			_, _ = fmt.Fprintf(errOut, "invalid integer %q; enter a value between %d and %d, or press Enter for %d\n", line, minVal, maxVal, def)
			if w.sawEOF {
				return def
			}
			continue
		}
		return n
	}
}

// promptYesNo accepts y/yes/n/no (case-insensitive). Empty input keeps the
// default. Anything else re-prompts. Matched against the same set of answers
// most CLIs accept so muscle memory works. Bails on EOF after surfacing the
// last bad answer so the wizard doesn't loop forever on a closed stdin.
func promptYesNo(w *wizPrompter, out, errOut io.Writer, label string, def bool) bool {
	defStr := "n"
	if def {
		defStr = "y"
	}
	for {
		_, _ = fmt.Fprintf(out, "%s (y/n) [%s]: ", label, defStr)
		line := strings.ToLower(w.readLine())
		switch line {
		case "":
			return def
		case "y", "yes":
			return true
		case "n", "no":
			return false
		default:
			_, _ = fmt.Fprintf(errOut, "please answer y or n (got %q)\n", line)
			if w.sawEOF {
				return def
			}
		}
	}
}

// splitAndTrim splits a comma-separated string and returns the non-empty,
// whitespace-trimmed parts. Used for the Keeper hosts prompt where users may
// reasonably type "host1:9181, host2:9181" with a space after the comma.
func splitAndTrim(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// renderWizardYAML emits a fully assembled YAML config from the answers. It
// is the *only* renderer in click-dog; both `click-dog init` and install.sh
// (via the binary) reach the on-disk YAML through this function. The
// invariant is enforced by TestRenderWizardYAML_NeverEmitsTopLevelOtel.
//
// The output layout matches examples/click-dog-<profile>.yaml so a user
// comparing renderer output to the tracked example sees the same shape; the
// parity test (TestWizard_ParityWithProfileTemplates) DeepEquals the parsed
// configs so the example stays a regression gate against renderer drift.
func renderWizardYAML(a wizardAnswers) string {
	var b strings.Builder

	b.WriteString("# Generated by `click-dog init`.\n")
	// Link the published reference, not a repo-relative path: this file is
	// written onto an installed host that has no docs/ directory.
	fmt.Fprintf(&b, "# Profile: %s. See https://click-dog.com/configuration/ for the full key reference.\n\n", a.Profile)

	b.WriteString("clickhouse:\n")
	fmt.Fprintf(&b, "  host: %s\n", yamlScalar(a.CHHost))
	fmt.Fprintf(&b, "  port: %d\n", a.CHPort)
	b.WriteString("  database: system\n")
	// `minimal` deliberately omits `username:` in its example; the ClickHouse
	// driver uses its default user when the field is empty. Mirror that here ONLY
	// when the caller didn't override --ch-user: if they explicitly asked
	// for a non-default username, emit it regardless of profile so the
	// rendered config authenticates as the user they asked for. Without
	// this guard, `click-dog init --profile minimal --ch-user monitoring`
	// silently produced a config that authenticates as `default`.
	if user := resolveCHUser(a.Profile, a.CHUser); a.Profile != "minimal" || user != "default" {
		fmt.Fprintf(&b, "  username: %s\n", yamlScalar(user))
	}
	if a.CHPasswordFile != "" {
		// File-based secret: keep the password out of the process environment.
		// install.sh uses this so the systemd unit needs no EnvironmentFile.
		fmt.Fprintf(&b, "  password_file: %s\n", yamlScalar(a.CHPasswordFile))
	} else {
		b.WriteString("  password: ${CLICKHOUSE_PASSWORD}\n")
	}
	if a.CHSecure {
		b.WriteString("  secure: true\n")
	}
	// Cluster topology: name the cluster and wrap span reads in cluster(...).
	// Emitted only in cluster mode, so the sidecar default stays byte-identical
	// to examples/*.yaml (parity gate).
	if a.UseClusterQueries {
		fmt.Fprintf(&b, "  cluster: %s\n", yamlScalar(a.Cluster))
		b.WriteString("  use_cluster_queries: true\n")
	}
	// Profile-specific clickhouse: hardening. Production carries the
	// connection-cap + query-timeout knobs; paranoid stacks tighter limits
	// on top.
	b.WriteString(clickhouseHardeningForProfile(a.Profile))
	b.WriteByte('\n')

	// Emitted for every profile: the operator deciding where spans go is the
	// same one who must choose the query-text privacy posture below.
	b.WriteString("# filters.query_text_mode controls whether raw SQL crosses the export boundary.\n")
	b.WriteString("# The default, normalized_only, keeps SQL literals out of exports; set raw\n")
	b.WriteString("# only if the backend may store them.\n")
	b.WriteString("# See https://click-dog.com/filtering/#query-text-export-modes.\n")
	b.WriteString("exporters:\n")
	b.WriteString("  otel:\n")
	fmt.Fprintf(&b, "    - collector_address: %s\n", yamlScalar(a.OTELCollector))
	fmt.Fprintf(&b, "      service_name: %s\n", yamlScalar(a.OTELService))
	if secure := a.otelSecureToRender(); secure != nil {
		fmt.Fprintf(&b, "      secure: %t\n", *secure)
		if a.OTELCACert != "" {
			fmt.Fprintf(&b, "      ca_cert: %s\n", yamlScalar(a.OTELCACert))
		}
	} else {
		b.WriteString(otelSecureRuleComment("      "))
	}
	if a.SplunkHECEnabled {
		b.WriteString("  splunk_hec:\n")
		fmt.Fprintf(&b, "    - endpoint: %s\n", yamlScalar(a.SplunkEndpoint))
		b.WriteString("      token: ${SPLUNK_HEC_TOKEN}\n")
	}
	b.WriteByte('\n')

	if len(a.KeeperHosts) > 0 {
		b.WriteString("ha:\n")
		b.WriteString("  keeper:\n")
		b.WriteString("    hosts:\n")
		for _, h := range a.KeeperHosts {
			fmt.Fprintf(&b, "      - %s\n", yamlScalar(h))
		}
		b.WriteString("    # secure: true\n")
		b.WriteString("    # auth_user: ${KEEPER_USER}\n")
		b.WriteString("    # auth_password: ${KEEPER_PASSWORD}\n")
		b.WriteByte('\n')
	}

	b.WriteString(monitorSectionForProfile(a.Profile))
	b.WriteByte('\n')

	if metrics := metricsSectionForProfile(a.Profile); metrics != "" {
		b.WriteString(metrics)
		b.WriteByte('\n')
	}

	if health := healthSectionForProfile(a.Profile); health != "" {
		b.WriteString(health)
		b.WriteByte('\n')
	}

	if a.Profile == "paranoid" {
		b.WriteString("log_level: warn\n")
	} else {
		b.WriteString("log_level: info\n")
	}
	return b.String()
}

// yamlScalar encodes s as a YAML scalar safe to drop into an emitted
// document. The wizard reads user input via bufio and previously
// concatenated it into the document with fmt.Fprintf, which is wrong for
// values containing `#`, leading whitespace, `:` followed by space, or YAML
// indicator characters (`&`, `*`, `!`, `|`, `>`, `%`, `@`). Delegating to
// yaml.Marshal hands off the quoting decision to a parser-aware encoder.
//
// yaml.Marshal always appends a trailing newline; trim it so the result
// composes cleanly with the renderer's own line breaks.
func yamlScalar(s string) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		// yaml.Marshal of a string cannot fail in practice; if it ever did,
		// falling back to %q is the safest readable form for a YAML
		// double-quoted scalar (the escape syntaxes overlap enough that the
		// generated file still parses correctly for the vast majority of
		// inputs).
		return fmt.Sprintf("%q", s)
	}
	return strings.TrimRight(string(b), "\n")
}

// clickhouseHardeningForProfile returns the profile-specific clickhouse:
// hardening lines (each already indented two spaces). Returns empty for
// profiles that don't add hardening. Mirrors examples/click-dog-*.yaml.
//
// `production` carries a modest connection cap + 30s query timeout; without
// these the monitor could exhaust pooled connections under load. `paranoid`
// doubles down (1 conn, 5s timeout, half-default memory) for tighter envelopes.
func clickhouseHardeningForProfile(profile string) string {
	switch profile {
	case "production":
		return `  max_open_conns: 2
  max_idle_conns: 1
  query_timeout_s: 30
`
	case "paranoid":
		return `  query_timeout_s: 5
  max_open_conns: 1
  max_idle_conns: 1
  max_memory_usage: 52428800
`
	}
	return ""
}

// metricsSectionForProfile returns the metrics: block (each line at column
// 0) for the named profile, or empty for profiles that opt out.
//
// `production` enables the Prometheus scrape on :9090 by default — operators
// shipping a production install almost certainly want scrape coverage. It also
// turns on the OTLP self-metrics push (`otlp.enabled`), which reuses
// `exporters.otel[0]` — without it the shipped Datadog "Click-Dog: Health"
// dashboard reads `click_dog.*` metrics that were never exported and renders
// all-"No data". The line is written into the generated YAML (not defaulted in
// Go) so it's visible and one deletion away from off. `minimal` keeps the
// bare-essentials shape; `paranoid` likewise omits metrics so a
// load-constrained cluster doesn't get an extra listener — or a billable
// self-metrics stream — it didn't ask for.
func metricsSectionForProfile(profile string) string {
	if profile != "production" {
		return ""
	}
	return `metrics:
  enabled: true
  listen_address: ":9090"
  otlp:
    # Push click-dog's own health metrics over OTLP, reusing exporters.otel[0].
    # Feeds the Datadog "Click-Dog: Health" dashboard. Delete to disable.
    enabled: true
`
}

// healthSectionForProfile returns the dedicated health listener block for
// production installs. Keeping it out of minimal/paranoid avoids opening an
// extra listener in profiles that are intentionally sparse or constrained.
func healthSectionForProfile(profile string) string {
	if profile != "production" {
		return ""
	}
	return `health:
  enabled: true
  listen_address: ":8686"
`
}

// monitorSectionForProfile returns the monitor: block (and, for production,
// the trailing filters: block) tuned for the named profile. Values mirror
// examples/click-dog-<profile>.yaml — see renderWizardYAML's
// commentary on the duplication.
//
// Unknown profiles panic rather than fall back to production silently:
// registering a new profile in `profiles` without wiring it through here
// would otherwise hand the user a misconfigured starter under the name
// they asked for.
//
// The production filters: block carries a `blacklist_operations` list that
// drops high-volume engine-internal spans at the SQL level.
func monitorSectionForProfile(profile string) string {
	switch profile {
	case "production":
		return `monitor:
  enabled: true
  min_trace_duration_ms: 1000
  check_interval_s: 30
  max_spans_per_cycle: 5000
  dedup_cache_size: 100000
  circuit_breaker:
    enabled: true
    failure_threshold: 3
    success_threshold: 1
    reset_timeout_s: 60
  backoff:
    enabled: true
    max_interval_s: 300
    backoff_factor: 2.0

filters:
  query_text_mode: normalized_only # raw | redacted | normalized_only | none
  blacklist_operations:
    - "MergeTreeSource"
    - "MergeTreeMarksLoader"
    - "MergeTreeIndex"
    - "MergeTreeSequentialSource"
    - "VFSWrite"
    - "WriteBufferFromS3"
    - "ConcurrentJoin"
    - "QueryPipelineEx"
    - "ThreadPoolRead"
    - "Formatter"
`
	case "minimal":
		return `monitor:
  enabled: true
  min_trace_duration_ms: 1000
  check_interval_s: 30

# Recommended before real use: drop high-volume engine-internal spans at the
# SQL level. They carry no clickhouse.query_id, so leaving them in drives the
# Health dashboard's "spans with query_id" tile toward zero and inflates ingest
# ~10-100x. The production profile enables this list; uncomment to use it here.
# filters:
#   query_text_mode: normalized_only # raw | redacted | normalized_only | none
#   blacklist_operations:
#     - "MergeTreeSource"
#     - "MergeTreeMarksLoader"
#     - "MergeTreeIndex"
#     - "MergeTreeSequentialSource"
#     - "VFSWrite"
#     - "WriteBufferFromS3"
#     - "ConcurrentJoin"
#     - "QueryPipelineEx"
#     - "ThreadPoolRead"
#     - "Formatter"
`
	case "paranoid":
		return `monitor:
  enabled: true
  min_trace_duration_ms: 5000
  check_interval_s: 60
  lookback_buffer_s: 30
  max_spans_per_cycle: 500
  batch_size: 50
  batch_delay_ms: 100
  dedup_cache_size: 5000
  max_query_length: 10000
  circuit_breaker:
    enabled: true
    failure_threshold: 2
    success_threshold: 2
    reset_timeout_s: 120
  backoff:
    enabled: true
    max_interval_s: 600
    backoff_factor: 3.0
  canary:
    enabled: true
    threshold_duration_ms: 60000

filters:
  # Never export raw SQL in the paranoid profile. If ClickHouse cannot provide
  # a normalized preview, query text is omitted rather than falling back.
  query_text_mode: normalized_only
  # Both lists are ACTIVE here (unlike minimal's commented block): paranoid's
  # max_spans_per_cycle budget would otherwise fill with engine-internal spans
  # instead of the slow query spans it exists to catch, and aggressive dropping
  # is the profile's whole point. Engine ops carry no clickhouse.query_id.
  # With blacklist_queries set, a distributed query's spans are exported only
  # from the server the client sent it to. The other servers' part is withheld,
  # because ClickHouse rewrites the SQL it sends them.
  blacklist_queries:
    - "^SYSTEM"
    - "^INSERT INTO.*\\.inner\\."
  blacklist_operations:
    - "MergeTreeSource"
    - "MergeTreeMarksLoader"
    - "MergeTreeIndex"
    - "MergeTreeSequentialSource"
    - "VFSWrite"
    - "WriteBufferFromS3"
    - "ConcurrentJoin"
    - "QueryPipelineEx"
    - "ThreadPoolRead"
    - "Formatter"
`
	default:
		panic(fmt.Sprintf(
			"click-dog bug: wizard has no monitor block for profile %q; add a case here when extending the profiles registry",
			profile))
	}
}

// otelSecureToRender returns the exporters.otel[0].secure value a renderer
// writes, or nil when the key is left out for the rule comment. The key is
// written whenever the collector is not loopback (an env-expanded or remote
// address cannot tell a reader its transport), whenever a value was chosen,
// and as true beside a CA. It is left out only for a loopback collector left
// to the automatic choice, so that editing the address later yields TLS
// rather than a false written for localhost.
func (a wizardAnswers) otelSecureToRender() *bool {
	return otelSecureToRender(a.OTELCollector, a.OTELSecure, a.OTELCACert != "")
}

func otelSecureToRender(collector string, secure *bool, hasCA bool) *bool {
	if hasCA {
		v := true
		return &v
	}
	if secure != nil {
		return secure
	}
	if config.IsLoopbackOTLPTarget(collector) {
		return nil
	}
	v := true
	return &v
}

// otelTransportSummary names the transport the rendered exporter will use,
// and its source as `click-dog validate` will report it for the written file:
// a key the renderer writes is explicit, an omitted one automatic.
func (a wizardAnswers) otelTransportSummary() string {
	hasCA := a.OTELCACert != ""
	secure, source := config.ResolveOTLPTransport(a.OTELCollector, otelSecureToRender(a.OTELCollector, a.OTELSecure, hasCA), hasCA)
	return config.TransportSummary(a.OTELCollector, secure, source)
}

// otelSecureRuleComment is what every renderer writes in place of an omitted
// exporters.otel[].secure. Keep the wording in step with the Ansible template
// and the deploy templates, which render the same two lines.
func otelSecureRuleComment(indent string) string {
	return indent + "# secure omitted: plaintext while collector_address is loopback (localhost,\n" +
		indent + "# 127.0.0.0/8, ::1, unix:), TLS for any other collector. Set it to override.\n"
}
