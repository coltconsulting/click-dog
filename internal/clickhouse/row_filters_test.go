package clickhouse

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAddRowFilters_SQLAndParams(t *testing.T) {
	r := &ClickHouseReader{
		whitelistUsers:   []string{"app"},
		blacklistUsers:   []string{"backup"},
		blacklistQueries: []string{"secret", "(?i)password"},
		clientPrefixes:   []string{"10.0.0.0/8", "2001:db8::/32"},
	}
	b := &queryLogBuilder{}
	b.addRowFilters(r, queryLogRows)

	want := judgedByQuery +
		" AND " + rowUserSQL + " IN ?" +
		" AND user NOT IN ? AND initial_user NOT IN ?" +
		" AND NOT match(query, ?) AND NOT match(query, ?)" +
		" AND (isIPAddressInRange(" + rowAddressSQL + ", ?) OR isIPAddressInRange(" + rowAddressSQL + ", ?))"
	if b.query != want {
		t.Errorf("SQL =\n%s\nwant\n%s", b.query, want)
	}
	wantParams := []interface{}{
		[]string{"app"}, []string{"backup"}, []string{"backup"},
		"secret", "(?i)password",
		"10.0.0.0/8", "2001:db8::/32",
	}
	if !reflect.DeepEqual(b.params, wantParams) {
		t.Errorf("params = %#v, want %#v", b.params, wantParams)
	}
}

// clientOnly keeps client queries, and secondary queries with no client query
// to be counted under.
const clientOnly = " AND (is_initial_query OR initial_query_id = '')"

// judgedByQuery and judgedByUser take its place under blacklist_queries, and
// under blacklist_users alone.
const (
	judgedByQuery = " AND is_initial_query AND NOT startsWith(http_user_agent, 'ClickHouse/')"
	judgedByUser  = " AND (is_initial_query OR (initial_query_id = '' AND initial_user != ''))"
)

// TestAddRowFilters_ClientQueriesOnly pins that every row read keeps client
// queries only, with no filter configured, and drops async insert flushes from
// query_log when query_kind is known to exist on every replica.
func TestAddRowFilters_ClientQueriesOnly(t *testing.T) {
	for _, tt := range []struct {
		name    string
		kind    bool
		table   rowTable
		wantSQL string
	}{
		{"query_log with query_kind", true, queryLogRows, clientOnly + " AND query_kind != 'AsyncInsertFlush'"},
		{"query_log without query_kind", false, queryLogRows, clientOnly},
		{"system.processes", true, processRows, clientOnly},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &queryLogBuilder{}
			b.addRowFilters(&ClickHouseReader{queryLogOperation: tt.kind}, tt.table)
			if b.query != tt.wantSQL || len(b.params) != 0 {
				t.Errorf("SQL = %q params %v, want %q and no params", b.query, b.params, tt.wantSQL)
			}
		})
	}
}

// TestAddRowFilters_LeavesOutWorkTheBlacklistsCannotJudge pins which rows each
// blacklist leaves out: the live path withholds the spans of the same queries.
func TestAddRowFilters_LeavesOutWorkTheBlacklistsCannotJudge(t *testing.T) {
	for _, tt := range []struct {
		name           string
		queries, users []string
		want           string
	}{
		{"no blacklist", nil, nil, clientOnly},
		{"blacklist_users", nil, []string{"backup"}, judgedByUser + " AND user NOT IN ? AND initial_user NOT IN ?"},
		{"blacklist_queries", []string{"secret"}, nil, judgedByQuery + " AND NOT match(query, ?)"},
		{"both", []string{"secret"}, []string{"backup"}, judgedByQuery + " AND user NOT IN ? AND initial_user NOT IN ? AND NOT match(query, ?)"},
	} {
		for _, table := range []rowTable{queryLogRows, processRows} {
			b := &queryLogBuilder{}
			b.addRowFilters(&ClickHouseReader{blacklistQueries: tt.queries, blacklistUsers: tt.users}, table)
			if b.query != tt.want {
				t.Errorf("%s, table %d: SQL =\n%s\nwant\n%s", tt.name, table, b.query, tt.want)
			}
		}
	}
}

// Every builder that returns query_log or system.processes rows or
// aggregates must carry the row filters: analyze, its notifications, and
// backfill read them directly, and an aggregate cannot be filtered later.
func TestRowFilters_ReachEveryRowBuilder(t *testing.T) {
	start := time.Unix(1000, 0).UTC()
	end := time.Unix(2000, 0).UTC()
	builders := []struct {
		name    string
		clauses int
		flushes int // async insert flush exclusions: query_log reads only
		build   func(*ClickHouseReader) *queryLogBuilder
	}{
		{"slow queries", 1, 1, func(r *ClickHouseReader) *queryLogBuilder {
			return r.slowQueriesBuilder(100, 0, 0, time.Hour, 10)
		}},
		{"slow queries in range, first page", 1, 1, func(r *ClickHouseReader) *queryLogBuilder {
			return r.slowQueriesInRangePageBuilder(100, 0, 0, start, end, nil, 10)
		}},
		{"slow queries in range, later page", 1, 1, func(r *ClickHouseReader) *queryLogBuilder {
			return r.slowQueriesInRangePageBuilder(100, 0, 0, start, end, &QueryLogCursor{EventTime: start, QueryID: "q1"}, 10)
		}},
		{"recent candidates", 1, 1, func(r *ClickHouseReader) *queryLogBuilder {
			return r.recentQueryCandidatesBuilder(RecentQueryCandidateOptions{StartTime: start, EndTime: end, Limit: 10})
		}},
		{"current candidates", 1, 0, func(r *ClickHouseReader) *queryLogBuilder {
			return r.currentQueryCandidatesBuilder(CurrentQueryCandidateOptions{Limit: 10})
		}},
		// The outer rows and the subquery that picks the queries are both
		// filtered, so a family's numbers and its rank agree.
		{"query family exact groups", 2, 2, func(r *ClickHouseReader) *queryLogBuilder {
			return r.queryFamilyExactGroupsBuilder(QueryFamilyRollupOptions{StartTime: start, EndTime: end, MinExecutionCount: 1, ExactGroupLimit: 10})
		}},
		{"query family dimension counts", 1, 1, func(r *ClickHouseReader) *queryLogBuilder {
			return r.queryFamilyDimensionCountsBuilder(dimensionCountOpts())
		}},
	}
	for _, tt := range builders {
		t.Run(tt.name, func(t *testing.T) {
			r := &ClickHouseReader{
				queryLogSelect:     buildQueryLogSQL(queryLogSelectSQL, "system.query_log", true),
				queryFamilySelect:  strings.ReplaceAll(queryFamilyExactGroupsSQL, tblQueryLog, "system.query_log"),
				currentQuerySelect: buildCurrentQuerySQL(currentQueryCandidatesSelectSQL, "system.processes", true),
				queryLogRef:        "system.query_log",
				processesRef:       "system.processes",
				queryLogNormalized: true,
				queryLogOperation:  true,
				blacklistQueries:   []string{"secret"},
				clientPrefixes:     []string{"10.0.0.0/8"},
			}
			b := tt.build(r)
			if got := strings.Count(b.query, "AND NOT match(query, ?)"); got != tt.clauses {
				t.Errorf("blacklist_queries clauses = %d, want %d:\n%s", got, tt.clauses, b.query)
			}
			if got := strings.Count(b.query, "isIPAddressInRange("+rowAddressSQL+", ?)"); got != tt.clauses {
				t.Errorf("whitelist_ips clauses = %d, want %d:\n%s", got, tt.clauses, b.query)
			}
			if got := strings.Count(b.query, judgedByQuery); got != tt.clauses {
				t.Errorf("client-query clauses = %d, want %d:\n%s", got, tt.clauses, b.query)
			}
			if got := strings.Count(b.query, "query_kind != 'AsyncInsertFlush'"); got != tt.flushes {
				t.Errorf("async insert flush clauses = %d, want %d:\n%s", got, tt.flushes, b.query)
			}
			if strings.Contains(b.query, "initial_query_id NOT IN") {
				t.Errorf("a client-only read needs no initial-query lookup:\n%s", b.query)
			}
			if got := countParam(b.params, "secret"); got != tt.clauses {
				t.Errorf("pattern params = %d, want %d: %v", got, tt.clauses, b.params)
			}
			if got := countParam(b.params, "10.0.0.0/8"); got != tt.clauses {
				t.Errorf("prefix params = %d, want %d: %v", got, tt.clauses, b.params)
			}
			if got, want := strings.Count(b.query, "?"), len(b.params); got != want {
				t.Errorf("placeholders = %d, params = %d:\n%s", got, want, b.query)
			}
		})
	}
}

func countParam(params []interface{}, want string) int {
	n := 0
	for _, p := range params {
		if s, ok := p.(string); ok && s == want {
			n++
		}
	}
	return n
}

func TestSetRowFilters_NormalizesClientPrefixes(t *testing.T) {
	r := &ClickHouseReader{}
	if err := r.setRowFilters([]string{"secret"}, []string{"::ffff:10.0.0.1", "10.1.2.3/8", "2001:DB8::1"}); err != nil {
		t.Fatalf("setRowFilters: %v", err)
	}
	want := []string{"10.0.0.1/32", "10.0.0.0/8", "2001:db8::1/128"}
	if !reflect.DeepEqual(r.clientPrefixes, want) {
		t.Errorf("clientPrefixes = %v, want %v", r.clientPrefixes, want)
	}
	if !reflect.DeepEqual(r.blacklistQueries, []string{"secret"}) {
		t.Errorf("blacklistQueries = %v", r.blacklistQueries)
	}
	if err := r.setRowFilters(nil, []string{"not-an-ip"}); err == nil {
		t.Error("an invalid whitelist_ips entry should fail")
	}
}

// TestRowFilterColumns_JudgeAnOrphanByItsOwnColumns pins the one exception to
// judging the originating client: a secondary query with no initial query ID,
// whose initial_* values its client chose, is judged on its own user and
// address.
func TestRowFilterColumns_JudgeAnOrphanByItsOwnColumns(t *testing.T) {
	if want := "if((NOT is_initial_query AND initial_query_id = ''), user, if(initial_user != '', initial_user, user))"; rowUserSQL != want {
		t.Errorf("rowUserSQL =\n%s\nwant\n%s", rowUserSQL, want)
	}
	if !strings.HasPrefix(rowAddressSQL, "replaceRegexpOne(if((NOT is_initial_query AND initial_query_id = '') OR toString(initial_address) IN ('::', '::ffff:0.0.0.0'), toString(address), toString(initial_address))") {
		t.Errorf("rowAddressSQL does not judge an orphan by its own address:\n%s", rowAddressSQL)
	}
}
