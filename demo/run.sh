#!/usr/bin/env bash
# Click-Dog demo: one query regression, from first alert to proven fix.
#
# A release widens a dashboard's date range. The query keeps its shape and
# gets slow. The demo catches it against a saved baseline, drills
# into the trace to find the shard doing the work, shows the same trace under
# the application's request in Jaeger, then proves the fix.
#
# Usage:
#   demo/run.sh [run]   Start the stack and play the whole story (default)
#   demo/run.sh up      Start the stack and load the data only
#   demo/run.sh down    Stop the stack and delete its data and reports
#
# Environment:
#   CLICK_DOG           click-dog binary (default: ./click-dog at the repo
#                       root; `make run-demo` builds it first)
#   DEMO_PAUSE          1 waits for Enter between steps, 0 never waits
#                       (default: 1 on a terminal, 0 otherwise)
#   CLICKHOUSE_VERSION  ClickHouse server image tag (default: 26.8)
#
# Needs Docker with Compose v2, curl and perl.
#
# Works on the bash 3.2 that macOS ships: no associative arrays, no mapfile.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEMO="$ROOT/demo"
OUT="$DEMO/out"
CONFIG="$DEMO/demo.yaml"
COMPOSE_FILE="$DEMO/docker-compose.yml"
CLICK_DOG="${CLICK_DOG:-$ROOT/click-dog}"

CH_HTTP="http://127.0.0.1:28123"
OTLP_HTTP="http://127.0.0.1:24318"
JAEGER_API="http://127.0.0.1:26686"
JAEGER_UI="http://localhost:26686"

# The monitoring user's password, as demo/clickhouse/users.xml sets it. A
# fixed demo value: the stack listens on loopback only.
export CLICKHOUSE_PASSWORD="click-dog-demo"

# The large tenant. 1001 % 3 = 2, so all of its rows live on the third shard.
BIG_TENANT=1001
SMALL_TENANT_ROWS=2000000
BIG_TENANT_ROWS=14000000

# The dashboard query runs this many times per phase. The regression check
# needs at least 20 executions in each window.
DASHBOARD_RUNS=30

BASELINE="$OUT/baseline.json"
APP_SPANS="$OUT/app-spans.json"
EXPORTER_LOG="$OUT/click-dog.log"
EXPORTER_PID=""

if [ -t 1 ]; then
	BOLD="$(printf '\033[1m')"
	DIM="$(printf '\033[2m')"
	RESET="$(printf '\033[0m')"
else
	BOLD=""
	DIM=""
	RESET=""
fi

if [ -z "${DEMO_PAUSE:-}" ]; then
	if [ -t 0 ] && [ -t 1 ]; then DEMO_PAUSE=1; else DEMO_PAUSE=0; fi
fi

die() {
	echo "demo: $*" >&2
	exit 1
}

say() {
	printf '%s\n' "$*"
}

step() {
	printf '\n%s== %s ==%s\n\n' "$BOLD" "$*" "$RESET"
}

pause() {
	[ "$DEMO_PAUSE" = 1 ] || return 0
	printf '\n%s[Enter to continue]%s ' "$DIM" "$RESET"
	read -r _ || true
}

# The explicit project name wins over a COMPOSE_PROJECT_NAME in the caller's
# environment, which would point `down -v` at another project.
compose() {
	docker compose -p click-dog-demo -f "$COMPOSE_FILE" "$@"
}

# ch N [clickhouse-client args...]: run clickhouse-client on node N as the
# default user. SQL on stdin is passed through.
ch() {
	local node=$1
	shift
	docker exec -i "click-dog-demo-ch$node" clickhouse-client "$@"
}

need() {
	command -v "$1" >/dev/null 2>&1 || die "$1 not found; the demo needs $2"
}

now_ns() {
	perl -MTime::HiRes=time -e 'printf "%.0f\n", time * 1e9'
}

# show CMD...: print a click-dog command the way an operator would type it,
# run it, and leave its exit status in LAST_STATUS and its output in
# LAST_OUTPUT. Never fails the script by itself: each caller states the exit
# status the story expects.
LAST_STATUS=0
LAST_OUTPUT=""
show() {
	local shown="click-dog" arg
	for arg in "$@"; do
		case "$arg" in
			"$DEMO"/*) arg="demo/${arg#"$DEMO"/}" ;;
		esac
		shown="$shown $arg"
	done
	printf '%s$ %s%s\n' "$BOLD" "$shown" "$RESET"
	LAST_STATUS=0
	LAST_OUTPUT="$("$CLICK_DOG" "$@" 2>&1)" || LAST_STATUS=$?
	printf '%s\n' "$LAST_OUTPUT"
	printf '%s(exit status %d)%s\n' "$DIM" "$LAST_STATUS" "$RESET"
}

expect_status() {
	[ "$LAST_STATUS" -eq "$1" ] ||
		die "expected exit status $1 here, got $LAST_STATUS; the demo did not play out as written"
}

# ---------------------------------------------------------------------------
# Stack
# ---------------------------------------------------------------------------

stack_up() {
	need docker "Docker with Compose v2"
	mkdir -p "$OUT"
	say "Starting three ClickHouse shards and Jaeger (the first run downloads the"
	say "images)..."
	compose up -d --wait --quiet-pull >"$OUT/compose.log" 2>&1 || {
		cat "$OUT/compose.log" >&2
		die "the demo stack did not start; see: docker compose -p click-dog-demo -f demo/docker-compose.yml logs"
	}

	local node
	for node in 1 2 3; do
		ch "$node" --multiquery <"$DEMO/sql/schema.sql"
	done

	# Any other row count is a load that was interrupted: start it over. The
	# interrupted INSERT can still be running on the server, so stop it first.
	local expected_rows=$((3 * SMALL_TENANT_ROWS + BIG_TENANT_ROWS))
	if [ "$(ch 1 -q 'SELECT count() FROM demo.events')" != "$expected_rows" ]; then
		say "Loading two years of events: 200 small tenants per shard, and one large"
		say "tenant ($BIG_TENANT) whose rows all sit on the third shard..."
		for node in 1 2 3; do
			ch "$node" -q "KILL QUERY WHERE user = 'default' AND query LIKE '%INSERT INTO demo.events_local%' AND query_id != queryID() SYNC FORMAT Null"
			ch "$node" -q 'TRUNCATE TABLE demo.events_local'
			ch "$node" --param_shard="$((node - 1))" --param_tenant=-1 \
				--param_row_count="$SMALL_TENANT_ROWS" <"$DEMO/sql/load.sql"
		done
		ch 3 --param_shard=2 --param_tenant="$BIG_TENANT" \
			--param_row_count="$BIG_TENANT_ROWS" <"$DEMO/sql/load.sql"
	fi

	# ClickHouse creates its log tables on first write. Flushing creates them
	# now, so the first cluster-wide read finds them on every node.
	for node in 1 2 3; do
		ch "$node" -q 'SYSTEM FLUSH LOGS'
	done

	say
	ch 1 --format PrettyCompactMonoBlock -q "
		SELECT hostName() AS server, count() AS events, uniqExact(tenant_id) AS tenants
		FROM clusterAllReplicas('demo', demo.events_local)
		GROUP BY server ORDER BY server"
}

stack_down() {
	need docker "Docker with Compose v2"
	compose down -v --remove-orphans
	rm -rf "$OUT"
}

flush_logs() {
	local node
	for node in 1 2 3; do
		ch "$node" -q 'SYSTEM FLUSH LOGS'
	done
}

start_exporter() {
	"$CLICK_DOG" --config "$CONFIG" >"$EXPORTER_LOG" 2>&1 &
	EXPORTER_PID=$!
	sleep 1
	kill -0 "$EXPORTER_PID" 2>/dev/null || {
		cat "$EXPORTER_LOG" >&2
		die "click-dog did not stay up; its log is above"
	}
}

stop_exporter() {
	[ -n "$EXPORTER_PID" ] || return 0
	kill "$EXPORTER_PID" 2>/dev/null || true
	wait "$EXPORTER_PID" 2>/dev/null || true
	EXPORTER_PID=""
}

# ---------------------------------------------------------------------------
# Workload
#
# Each request does what a traced service does: it opens its own span, sends
# the query over HTTP with a W3C traceparent header and a log_comment naming
# the service, the query and the release, and reports its span over OTLP.
# ---------------------------------------------------------------------------

QUERIES_SENT=0

# send_query USER APP QUERY_NAME RELEASE ROUTE SQL
send_query() {
	local user=$1 app=$2 query_name=$3 release=$4 route=$5 sql=$6
	local ids trace_id span_id log_comment start_ns end_ns status

	ids="$(od -An -tx1 -N24 /dev/urandom | tr -d ' \n')"
	trace_id="${ids:0:32}"
	span_id="${ids:32:16}"
	# {"app":"...","query_name":"...","release":"..."}, URL-encoded.
	log_comment="%7B%22app%22%3A%22${app}%22%2C%22query_name%22%3A%22${query_name}%22%2C%22release%22%3A%22${release}%22%7D"

	start_ns="$(now_ns)"
	status="$(curl --noproxy '*' -sS -o "$OUT/last-response" -w '%{http_code}' \
		-A "$app/$release" \
		-H "traceparent: 00-$trace_id-$span_id-01" \
		--data-binary "$sql" \
		"$CH_HTTP/?user=$user&log_comment=$log_comment")"
	end_ns="$(now_ns)"
	if [ "$status" != 200 ]; then
		cat "$OUT/last-response" >&2
		die "ClickHouse answered HTTP $status to the $query_name query"
	fi

	# The service's own span, the parent of the ClickHouse query span.
	[ ! -s "$APP_SPANS" ] || printf ',' >>"$APP_SPANS"
	printf '{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"%s"}},{"key":"service.version","value":{"stringValue":"%s"}}]},"scopeSpans":[{"scope":{"name":"click-dog-demo"},"spans":[{"traceId":"%s","spanId":"%s","name":"GET %s","kind":2,"startTimeUnixNano":"%s","endTimeUnixNano":"%s","attributes":[{"key":"http.request.method","value":{"stringValue":"GET"}},{"key":"http.route","value":{"stringValue":"%s"}}]}]}]}' \
		"$app" "$release" "$trace_id" "$span_id" "$route" "$start_ns" "$end_ns" "$route" >>"$APP_SPANS"

	QUERIES_SENT=$((QUERIES_SENT + 1))
	[ $((QUERIES_SENT % 6)) -ne 0 ] || printf '.'
}

send_app_spans() {
	[ -s "$APP_SPANS" ] || return 0
	{
		printf '{"resourceSpans":['
		cat "$APP_SPANS"
		printf ']}'
	} >"$OUT/app-spans-request.json"
	curl --noproxy '*' -fsS -o /dev/null -H 'Content-Type: application/json' \
		--data-binary "@$OUT/app-spans-request.json" "$OTLP_HTTP/v1/traces" ||
		die "could not send the application spans to Jaeger"
	: >"$APP_SPANS"
}

# workload RELEASE DAYS: one burst of traffic from three services. DAYS is the
# date range the revenue dashboard asks for; nothing else changes between
# releases.
workload() {
	local release=$1 days=$2
	local i tenant user app started

	QUERIES_SENT=0
	: >"$APP_SPANS"
	started="$(date +%s)"

	for i in $(seq 1 "$DASHBOARD_RUNS"); do
		# A small tenant that exists on shard i % 3.
		tenant=$((((i * 7) % 200) * 3 + (i % 3)))

		# The revenue dashboard, served by the web and mobile backends. Every
		# fourth request is for the large tenant.
		if [ $((i % 5)) -lt 3 ]; then
			user=dashboard_api app=dashboard-api
		else
			user=mobile_api app=mobile-api
		fi
		if [ $((i % 4)) -eq 0 ]; then
			send_query "$user" "$app" revenue_by_day "$release" /api/dashboards/revenue \
				"SELECT event_date, count() AS events, uniqExact(user_id) AS users, round(sum(revenue), 2) AS revenue FROM demo.events WHERE tenant_id = $BIG_TENANT AND event_date >= today() - $days GROUP BY event_date ORDER BY event_date"
		else
			send_query "$user" "$app" revenue_by_day "$release" /api/dashboards/revenue \
				"SELECT event_date, count() AS events, uniqExact(user_id) AS users, round(sum(revenue), 2) AS revenue FROM demo.events WHERE tenant_id = $tenant AND event_date >= today() - $days GROUP BY event_date ORDER BY event_date"
		fi

		# The rest of the traffic: seven other queries, a few times each.
		[ $((i % 5)) -eq 0 ] || continue
		send_query dashboard_api dashboard-api top_pages "$release" /api/dashboards/pages \
			"SELECT url, count() AS views FROM demo.events WHERE tenant_id = $tenant AND event_date >= today() - 7 AND event_type = 'page_view' GROUP BY url ORDER BY views DESC LIMIT 10"
		send_query dashboard_api dashboard-api active_users "$release" /api/dashboards/active-users \
			"SELECT uniq(user_id) AS active_users FROM demo.events WHERE tenant_id = $tenant AND event_date = today() - 1"
		send_query dashboard_api dashboard-api event_mix "$release" /api/dashboards/event-mix \
			"SELECT event_type, count() AS events FROM demo.events WHERE tenant_id = $tenant AND event_date >= today() - 7 GROUP BY event_type ORDER BY events DESC"
		send_query mobile_api mobile-api recent_events "$release" /api/feed \
			"SELECT event_time, event_type, url FROM demo.events WHERE tenant_id = $tenant AND event_date >= today() - 1 ORDER BY event_time DESC LIMIT 50"
		send_query mobile_api mobile-api session_count "$release" /api/sessions/count \
			"SELECT uniq(session_id) AS sessions FROM demo.events WHERE tenant_id = $tenant AND event_date >= today() - 7"
		send_query reports reports signups_by_day "$release" /reports/signups \
			"SELECT event_date, count() AS signups FROM demo.events WHERE tenant_id = $tenant AND event_type = 'signup' AND event_date >= today() - 30 GROUP BY event_date ORDER BY event_date"
		send_query reports reports purchase_totals "$release" /reports/purchases \
			"SELECT count() AS purchases, round(sum(revenue), 2) AS total, round(avg(revenue), 2) AS average FROM demo.events WHERE tenant_id = $tenant AND event_type = 'purchase' AND event_date >= today() - 30"
	done

	send_app_spans
	flush_logs
	printf '\n%d queries from release %s in %ds\n' \
		"$QUERIES_SENT" "$release" "$(($(date +%s) - started))"
}

# window_start: mark where the next analysis window begins. The pause keeps
# the window clear of everything that ran before it, including the window an
# earlier analysis saved or read.
WINDOW_START=0
window_start() {
	sleep 2
	WINDOW_START="$(date +%s)"
}

# lookback: the --lookback that reaches back to the last window_start. The
# extra second covers click-dog starting up in the next clock second; the
# pause in window_start leaves room for it.
lookback() {
	printf '%ds' "$(($(date +%s) - WINDOW_START + 1))"
}

# ---------------------------------------------------------------------------
# The story
# ---------------------------------------------------------------------------

play() {
	need curl "curl"
	need perl "perl"
	[ -x "$CLICK_DOG" ] ||
		die "no click-dog binary at $CLICK_DOG; run \`make run-demo\`, or set CLICK_DOG"

	mkdir -p "$OUT"
	rm -f "$BASELINE"

	step "Setup: a 3-shard ClickHouse cluster, Jaeger, and Click-Dog"
	stack_up
	start_exporter
	say
	say "Click-Dog is running beside the cluster as the read-only user"
	say "click_dog_monitor. It exports traces of 250 ms or more to Jaeger."
	pause

	step "1. A normal day: save a known-good baseline"
	say "Three services send their usual queries (release 2026.12.1)."
	window_start
	workload 2026.12.1 7
	say
	show analyze queries --config "$CONFIG" --lookback "$(lookback)" --save-baseline "$BASELINE"
	expect_status 0
	pause

	step "2. Release 2026.12.2 ships"
	say "The revenue dashboard now defaults to two years of data instead of 7 days."
	say "The query has the same shape. Only a number in it changed."
	window_start
	workload 2026.12.2 730
	pause

	step "3. Catch it: compare this window with the baseline"
	show analyze queries --config "$CONFIG" --lookback "$(lookback)" --baseline "$BASELINE" --fail-on warning
	expect_status 3
	say
	say "Exit status 3: a finding reached the --fail-on threshold. A CI job or a"
	say "cron run stops here."
	local hash
	hash="$(printf '%s\n' "$LAST_OUTPUT" | sed -n 's/.*--normalized-query-hash \([0-9][0-9]*\).*/\1/p' | head -1)"
	[ -n "$hash" ] || die "no latency regression finding in the report; the demo did not play out as written"
	pause

	step "4. Drill in: from the finding to one slow execution"
	say "The finding names the query's hash. List its slowest recent executions:"
	say
	show analyze trace --config "$CONFIG" --lookback "$(lookback)" --normalized-query-hash "$hash" --candidate-limit 4
	expect_status 0
	local query_id
	query_id="$(printf '%s\n' "$LAST_OUTPUT" | sed -n 's/.*query_id=\([^ ]*\).*/\1/p' | head -1)"
	[ -n "$query_id" ] || die "no execution of query hash $hash found; the demo did not play out as written"
	pause

	say
	say "Take the slowest one and fetch its trace, its query_log row, and its family:"
	say
	show analyze trace --config "$CONFIG" --lookback "$(lookback)" --query-id "$query_id" --fanout trace,stats,similar,findings
	expect_status 0
	local trace_id
	trace_id="$(printf '%s\n' "$LAST_OUTPUT" | sed -n 's/^ *trace_ids: *\([0-9a-f-]*\).*/\1/p' | head -1 | tr -d '-')"

	say
	say "The server= column names the server that recorded each span. clickhouse1"
	say "received the query and waited. clickhouse3 did the reading: the large"
	say "tenant's rows all live on that shard."
	pause

	step "5. The same trace, under the application's request"
	[ -n "$trace_id" ] || die "the drilldown printed no trace ID; the demo did not play out as written"
	wait_for_trace "$trace_id" ||
		die "trace $trace_id did not reach Jaeger within a minute; see demo/out/click-dog.log"
	say "Click-Dog exported the query's spans to Jaeger with the trace ID the"
	say "service sent, so they sit under the service's own request span:"
	say
	say "  $JAEGER_UI/trace/$trace_id"
	say
	say "Look for the three spans named 'query'. Their hostname attribute names"
	say "the server, and their log_comment.release attribute names the release."
	pause

	step "6. Release 2026.12.3 restores the 7-day default: prove the fix"
	local attempt
	for attempt in 1 2; do
		window_start
		workload 2026.12.3 7
		say
		show analyze queries --config "$CONFIG" --lookback "$(lookback)" --baseline "$BASELINE" --fail-on warning
		if [ "$LAST_STATUS" -ne 3 ] || [ "$attempt" -eq 2 ]; then break; fi
		say
		say "One stalled query on a busy machine is enough for a finding in a window"
		say "this short. Running the same traffic once more:"
		say
	done
	expect_status 0

	step "Done"
	say "The stack is still running:"
	say "  Jaeger UI:   $JAEGER_UI"
	say "  Baseline:    demo/out/baseline.json"
	say "  Stop it:     make run-demo-down"
}

# wait_for_trace TRACE_ID: wait until Jaeger holds ClickHouse spans for the
# trace. Click-Dog exports a trace once it has been quiet for 15 seconds, and
# polls every five.
wait_for_trace() {
	local trace_id=$1 i
	for i in $(seq 1 60); do
		if curl --noproxy '*' -fsS "$JAEGER_API/api/traces/$trace_id" 2>/dev/null |
			grep -q '"serviceName":"clickhouse"'; then
			return 0
		fi
		sleep 1
	done
	return 1
}

trap stop_exporter EXIT
# docker exec exits 0 on Ctrl-C, so without this the script would carry on.
trap 'exit 130' INT

case "${1:-run}" in
	run) play ;;
	up) stack_up ;;
	down) stack_down ;;
	-h | --help | help) sed -n '2,21p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' ;;
	*) die "unknown command '$1'; use run, up or down" ;;
esac
