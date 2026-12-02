package cursor

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/illegalstudio/lazyagent/internal/model"
)

// fakeDaemon serves ListSessions over h2c on a unix socket from rows (newest
// first), honoring limit and the updatedBeforeMs cursor, and points
// LAZYAGENT_CURSOR_DAEMON_DIR at it. It returns the number of calls made.
func fakeDaemon(t *testing.T, rows []map[string]any) *int {
	t.Helper()
	// Short path: macOS caps unix socket paths at 104 bytes, and t.TempDir is long.
	dir, err := os.MkdirTemp("", "ld")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "daemon.sock"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/agent.v1.AgentHostService/ListSessions", func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			Limit           int    `json:"limit"`
			UpdatedBeforeMs string `json:"updatedBeforeMs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		before, _ := strconv.ParseInt(req.UpdatedBeforeMs, 10, 64)
		page := []map[string]any{}
		for _, row := range rows {
			at, _ := time.Parse(time.RFC3339Nano, row["updatedAt"].(string))
			if before > 0 && at.UnixMilli() >= before {
				continue
			}
			if len(page) == req.Limit {
				break
			}
			page = append(page, row)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": page})
	})
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: mux, Protocols: &protocols}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	t.Setenv(daemonDirEnv, dir)
	t.Setenv("HOME", t.TempDir())
	return &calls
}

// row builds a ListSessions row updated age ago.
func row(id, status string, age time.Duration, pinnedAtMs int64) map[string]any {
	r := map[string]any{
		"sessionId":      id,
		"title":          "chat " + id,
		"status":         status,
		"updatedAt":      time.Now().Add(-age).UTC().Format(time.RFC3339Nano),
		"workspace":      map[string]any{"workspacePaths": []string{"/tmp/" + id}},
		"requestedModel": map[string]any{"modelId": "m-" + id},
	}
	if pinnedAtMs > 0 {
		r["marks"] = map[string]any{"pinnedAtMs": strconv.FormatInt(pinnedAtMs, 10)}
	}
	return r
}

func TestDiscoverSessionsFromDaemon(t *testing.T) {
	fakeDaemon(t, []map[string]any{
		row("run", daemonRunning, time.Minute, 200),
		row("ask", daemonAwaiting, 2*time.Minute, 0),
		row("idle", "AGENT_HOST_SESSION_STATUS_IDLE", 3*time.Minute, 100),
		row("old", "AGENT_HOST_SESSION_STATUS_IDLE", RecentWindow+time.Hour, 50),
		row("gone", "AGENT_HOST_SESSION_STATUS_IDLE", RecentWindow+2*time.Hour, 0),
	})

	sessions, err := DiscoverSessions(NewSessionCache())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*model.Session{}
	for _, s := range sessions {
		byID[s.SessionID] = s
	}
	if len(byID) != 4 || byID["old"] == nil || byID["gone"] != nil {
		t.Fatalf("sessions = %v, want run, ask, idle and old (pinned past RecentWindow), not gone", byID)
	}
	cases := map[string][2]bool{"run": {true, false}, "ask": {true, true}, "idle": {false, false}}
	for id, want := range cases {
		s := byID[id]
		if s.Running != want[0] || s.Blocked != want[1] || !s.HasRunFlag {
			t.Errorf("%s: running=%v blocked=%v hasRunFlag=%v, want %v %v true", id, s.Running, s.Blocked, s.HasRunFlag, want[0], want[1])
		}
	}
	if s := byID["run"]; s.Name != "chat run" || s.CWD != "/tmp/run" || s.Model != "m-run" || s.Agent != "cursor" {
		t.Errorf("run mapped to %+v", s)
	}
	if got := PinnedIDs(); !slices.Equal(got, []string{"old", "idle", "run"}) {
		t.Errorf("PinnedIDs() = %v, want [old idle run] (oldest pin first, old pin kept past the window)", got)
	}
}

// TestDaemonPagingKeepsOldPins checks paging runs to the end, dropping old
// unpinned rows and keeping old pinned ones.
func TestDaemonPagingKeepsOldPins(t *testing.T) {
	var rows []map[string]any
	for i := range daemonPageSize + 5 {
		rows = append(rows, row(strconv.Itoa(i), "AGENT_HOST_SESSION_STATUS_IDLE", time.Duration(i+1)*time.Second, 0))
	}
	for i := range daemonPageSize {
		rows = append(rows, row("stale"+strconv.Itoa(i), "AGENT_HOST_SESSION_STATUS_IDLE", RecentWindow+time.Duration(i+1)*time.Second, 0))
	}
	rows = append(rows, row("oldpin", "AGENT_HOST_SESSION_STATUS_IDLE", 2*RecentWindow, 1))
	calls := fakeDaemon(t, rows)

	got, err := listDaemonSessions(time.Now().Add(-RecentWindow))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != daemonPageSize+6 || *calls != 3 || got[len(got)-1].SessionID != "oldpin" {
		t.Fatalf("got %d rows in %d calls, want %d in 3 ending with oldpin", len(got), *calls, daemonPageSize+6)
	}
}

func TestDaemonFailureKeepsLastList(t *testing.T) {
	fakeDaemon(t, []map[string]any{row("a", daemonRunning, time.Minute, 0)})
	cache := NewSessionCache()
	if got := discoverDaemonSessions(cache); len(got) != 1 {
		t.Fatalf("first read = %d sessions, want 1", len(got))
	}
	t.Setenv(daemonDirEnv, t.TempDir())
	if got := discoverDaemonSessions(cache); len(got) != 1 || got[0].SessionID != "a" {
		t.Fatalf("after failure = %v, want the last good list", got)
	}
}

func TestNoDaemonFallsBackToStateDB(t *testing.T) {
	t.Setenv(daemonDirEnv, t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if hasDaemon() {
		t.Fatal("hasDaemon() = true with no socket")
	}
	if dir := DaemonSessionsDir(); dir != "" {
		t.Errorf("DaemonSessionsDir() = %q, want empty", dir)
	}
	if sessions, err := DiscoverSessions(NewSessionCache()); err != nil || len(sessions) != 0 {
		t.Errorf("DiscoverSessions() = %v, %v; want the empty state.vscdb result", sessions, err)
	}
}
