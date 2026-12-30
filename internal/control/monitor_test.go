package control

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/podopodo/db_accelerator/internal/buildinfo"
	"github.com/podopodo/db_accelerator/internal/config"
	"github.com/podopodo/db_accelerator/internal/lifecycle"
	"github.com/podopodo/db_accelerator/internal/relay"
	"github.com/podopodo/db_accelerator/internal/telemetry"
	"github.com/podopodo/db_accelerator/internal/upstream"
)

const testToken = "test-admin-token-0123456789"

type fakeGateway struct {
	fixedRelay
	recorder     *telemetry.Recorder
	disconnected []uint64
}

// tags: testkit
func (f *fakeGateway) Telemetry() *telemetry.Recorder { return f.recorder }

// tags: testkit
func (f *fakeGateway) Sessions() []telemetry.Session {
	return []telemetry.Session{{ID: 7, State: "idle"}}
}

// tags: testkit
func (f *fakeGateway) Disconnect(id uint64) bool {
	f.disconnected = append(f.disconnected, id)
	return id == 7
}

// tags: testkit
func monitoredHandler(token string) (*fakeGateway, http.Handler) {
	gateway := &fakeGateway{recorder: telemetry.New(), fixedRelay: fixedRelay{relay.Snapshot{Mode: "protocol-pooled", MaxConnections: 10, RejectionReasons: map[string]uint64{"queue_full": 3}}}}
	state := lifecycle.New(time.Now())
	return gateway, AppHandler(state, buildinfo.Current(), NewRuntime(state, config.Default(), gateway, nil, time.Now()), token)
}

// tags: testkit
func ask(handler http.Handler, method, path string, headers ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://127.0.0.1:9090"+path, nil)
	for index := 0; index < len(headers); index += 2 {
		request.Header.Set(headers[index], headers[index+1])
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

// tags: testkit
func login(t *testing.T, handler http.Handler) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"token":"`+testToken+`"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("login: %d", response.Code)
	}
	return strings.Split(response.Header().Get("Set-Cookie"), ";")[0]
}

// tags: admin_api, auth
func TestMonitorRoutesNeedALogin(t *testing.T) {
	gateway, handler := monitoredHandler(testToken)
	gateway.recorder.Statement(telemetry.Statement{Kind: "read", Digest: "SELECT ?", Total: time.Millisecond})
	cookie := login(t, handler)
	for path, want := range map[string]string{
		"/api/v1/series?window=15m": `"step_seconds":15`,
		"/api/v1/statements":        `"digest":"SELECT ?"`,
		"/api/v1/sessions":          `"can_disconnect":true`,
		"/api/v1/events":            `"events":`,
		"/metrics":                  `dba_statements_total{kind="read"} 1`,
	} {
		if code := ask(handler, http.MethodGet, path).Code; code != http.StatusUnauthorized {
			t.Errorf("%s without login: %d", path, code)
		}
		if response := ask(handler, http.MethodGet, path, "Cookie", cookie); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
			t.Errorf("%s: %d %s", path, response.Code, response.Body)
		}
	}
	if code := ask(handler, http.MethodGet, "/api/v1/series?window=9y", "Cookie", cookie).Code; code != http.StatusBadRequest {
		t.Errorf("unknown window: %d", code)
	}
}

// tags: admin_api, auth, session_list
func TestDisconnectOnlyWorksFromTheConsole(t *testing.T) {
	gateway, handler := monitoredHandler(testToken)
	cookie := login(t, handler)
	const path = "/api/v1/sessions/7/disconnect"
	for name, test := range map[string]struct {
		code    int
		path    string
		headers []string
	}{
		"no login":       {http.StatusUnauthorized, path, []string{consoleHeader, "1"}},
		"another site":   {http.StatusForbidden, path, []string{"Cookie", cookie}},
		"unknown client": {http.StatusNotFound, "/api/v1/sessions/8/disconnect", []string{"Cookie", cookie, consoleHeader, "1"}},
		"bad id":         {http.StatusNotFound, "/api/v1/sessions/x/disconnect", []string{"Cookie", cookie, consoleHeader, "1"}},
	} {
		if code := ask(handler, http.MethodPost, test.path, test.headers...).Code; code != test.code {
			t.Errorf("%s: %d, want %d", name, code, test.code)
		}
	}
	gateway.disconnected = nil
	if code := ask(handler, http.MethodPost, path, "Cookie", cookie, consoleHeader, "1").Code; code != http.StatusOK || len(gateway.disconnected) != 1 {
		t.Fatalf("disconnect: %d %v", code, gateway.disconnected)
	}
	_, open := monitoredHandler("")
	if code := ask(open, http.MethodPost, path, consoleHeader, "1").Code; code != http.StatusForbidden {
		t.Fatalf("a console without a token allowed an action: %d", code)
	}
}

// tags: admin_api, auth
func TestConsoleWithoutTokenRefusesForeignHostNames(t *testing.T) {
	_, handler := monitoredHandler("")
	for host, want := range map[string]int{"127.0.0.1:9090": 200, "localhost:9090": 200, "[::1]:9090": 200, "evil.example:9090": 403} {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		request.Host = host
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Errorf("%s: %d", host, response.Code)
		}
	}
}

// tags: prometheus, auth
func TestMetricsFormatAndBearerLogin(t *testing.T) {
	gateway, handler := monitoredHandler(testToken)
	for index := range 100 {
		gateway.recorder.Statement(telemetry.Statement{Kind: "read", Total: time.Duration(index) * time.Millisecond, Failed: index == 0})
	}
	if code := ask(handler, http.MethodGet, "/metrics", "Authorization", "Bearer wrong").Code; code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	response := ask(handler, http.MethodGet, "/metrics", "Authorization", "Bearer "+testToken)
	if response.Code != http.StatusOK {
		t.Fatalf("scrape: %d", response.Code)
	}
	declared, last := map[string]bool{}, -1.0
	lines := bufio.NewScanner(response.Body)
	for lines.Scan() {
		line := lines.Text()
		if name, ok := strings.CutPrefix(line, "# TYPE "); ok {
			declared[strings.Fields(name)[0]] = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		split := strings.LastIndexByte(line, ' ')
		value, err := strconv.ParseFloat(line[split+1:], 64)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		name, _, labelled := strings.Cut(line[:split], "{")
		base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, "_bucket"), "_sum"), "_count")
		if !declared[name] && !declared[base] {
			t.Errorf("%q has no type", name)
		}
		if labelled && strings.HasSuffix(name, "_bucket") {
			if value < last {
				t.Errorf("buckets must be cumulative: %q", line)
			}
			last = value
		}
	}
	if last != 100 {
		t.Errorf("the +Inf bucket is %v", last)
	}
	for range 5 {
		ask(handler, http.MethodGet, "/metrics", "Authorization", "Bearer wrong")
	}
	if code := ask(handler, http.MethodGet, "/metrics", "Authorization", "Bearer wrong").Code; code != http.StatusTooManyRequests {
		t.Fatalf("guessing is not limited: %d", code)
	}
}

// tags: metrics, admin_api
func TestVerdictNamesTheRealProblem(t *testing.T) {
	pooled := relay.Snapshot{Mode: "protocol-pooled", MaxConnections: 10, Active: 30, DatabaseLinks: 10}
	tooMany := relay.Snapshot{Mode: "protocol-pooled", MaxConnections: 200, Active: 3}
	direct := relay.Snapshot{Mode: "transparent", MaxConnections: 10, Active: 10}
	busy := telemetry.Point{Statements: 1000, WaitWorstMS: 40}
	slow := telemetry.Point{Statements: 1000, WaitWorstMS: 2300}
	failing := telemetry.Point{Statements: 1000, Failed: 400}
	for name, test := range map[string]struct {
		traffic  relay.Snapshot
		database string
		recent   recentTraffic
		level    string
		finding  string
	}{
		"idle":            {relay.Snapshot{Mode: "protocol-pooled"}, "ok", recentTraffic{}, "ok", "No client is connected"},
		"database down":   {pooled, "error", recentTraffic{refused: true}, "critical", "does not answer"},
		"database full":   {pooled, "full", recentTraffic{}, "warning", "share the 10 open ones"},
		"a busy moment":   {pooled, "ok", recentTraffic{Point: busy}, "ok", "30 clients share 10 database connections"},
		"long waits":      {pooled, "ok", recentTraffic{Point: slow}, "warning", "2.3 seconds"},
		"refusals":        {pooled, "ok", recentTraffic{Point: slow, refused: true}, "critical", "refused"},
		"mostly failing":  {pooled, "ok", recentTraffic{Point: failing}, "warning", "400 of the last 1000"},
		"limit too high":  {tooMany, "ok", recentTraffic{}, "warning", "allows 151 connections, fewer than the 200"},
		"direct and full": {direct, "ok", recentTraffic{}, "critical", "All 10 connections are taken"},
	} {
		database := UpstreamStatus{Status: test.database, Metadata: upstream.Metadata{MaxConnections: 151}}
		if test.database == "full" {
			database.Status, database.ErrorKind = "error", upstream.KindFull
		}
		level, finding, action := verdict(test.traffic, database, test.recent)
		if level != test.level || !strings.Contains(finding, test.finding) || action == "" {
			t.Errorf("%s: %s %q %q", name, level, finding, action)
		}
	}
	gateway, _ := monitoredHandler("")
	gateway.recorder.Event("error", "queue_timeout", "x")
	if !NewRuntime(lifecycle.New(time.Now()), config.Default(), gateway, nil, time.Now()).recent().refused {
		t.Error("a refusal in the last minute is not noticed")
	}
	encoded, err := json.Marshal(PressureStatus{Level: "ok"})
	if err != nil || !strings.Contains(string(encoded), `"level":"ok"`) {
		t.Fatal("the console needs the level")
	}
}
