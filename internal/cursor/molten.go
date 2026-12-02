package cursor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/illegalstudio/lazyagent/internal/model"
)

// Cursor 3.32+ runs the Agents window on Molten: chats live in the agent-host
// daemon, and state.vscdb no longer gets chat writes. The daemon answers
// Connect-RPC (JSON over h2c) on a unix socket.

const (
	daemonDirEnv    = "LAZYAGENT_CURSOR_DAEMON_DIR"
	listSessionsURL = "http://daemon/agent.v1.AgentHostService/ListSessions"
	daemonPageSize  = 200
	daemonTimeout   = 5 * time.Second

	daemonRunning  = "AGENT_HOST_SESSION_STATUS_RUNNING"
	daemonAwaiting = "AGENT_HOST_SESSION_STATUS_AWAITING_INPUT"
)

// daemonRow is the part of a ListSessions row lazyagent uses. int64 fields
// arrive as strings (proto3 JSON).
type daemonRow struct {
	SessionID string    `json:"sessionId"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updatedAt"`
	Workspace struct {
		WorkspacePaths []string `json:"workspacePaths"`
	} `json:"workspace"`
	RequestedModel struct {
		ModelID string `json:"modelId"`
	} `json:"requestedModel"`
	Marks struct {
		PinnedAtMs string `json:"pinnedAtMs"`
	} `json:"marks"`
}

// daemonDir returns the Molten agent-host daemon's directory, or "" when the
// home directory cannot be resolved. LAZYAGENT_CURSOR_DAEMON_DIR overrides it.
func daemonDir() string {
	if dir := os.Getenv(daemonDirEnv); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".grok", "agent-host-daemon")
}

// daemonSocket returns the daemon's Connect socket path, or "" when unknown.
func daemonSocket() string {
	dir := daemonDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "daemon.sock")
}

// DaemonSessionsDir returns the Molten daemon's sessions dir for WatchDirs, or
// "" when the daemon socket is absent (pre-Molten Cursor).
func DaemonSessionsDir() string {
	if !hasDaemon() {
		return ""
	}
	return filepath.Join(daemonDir(), "sessions")
}

// hasDaemon reports whether the Molten daemon socket exists, which decides
// between the daemon and the legacy state.vscdb reader.
func hasDaemon() bool {
	sock := daemonSocket()
	if sock == "" {
		return false
	}
	_, err := os.Stat(sock)
	return err == nil
}

var (
	clientMu     sync.Mutex
	client       *http.Client
	clientSocket string
)

// daemonClient returns an h2c client bound to socket, reused while the socket
// path is unchanged so connections stay pooled across discovery cycles.
func daemonClient(socket string) *http.Client {
	clientMu.Lock()
	defer clientMu.Unlock()
	if client != nil && clientSocket == socket {
		return client
	}
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	client = &http.Client{
		Timeout: daemonTimeout,
		Transport: &http.Transport{
			Protocols: &protocols,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}
	clientSocket = socket
	return client
}

// listDaemonSessions pages ListSessions (newest first, top-level chats, no
// archived ones) to the end and returns the rows updated after cutoff plus
// every pinned row, however old. ListSessions has no pinned-only filter.
// ponytail: reads the whole non-archived list each cycle (~730 rows, 4 pages,
// ~13 ms on Gondor, Dec 2026); stop at cutoff and cache old pins if it grows.
func listDaemonSessions(cutoff time.Time) ([]daemonRow, error) {
	httpClient := daemonClient(daemonSocket())
	var rows []daemonRow
	req := map[string]any{"allWorkspaces": true, "limit": daemonPageSize}
	for {
		page, err := listDaemonPage(httpClient, req)
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			if row.UpdatedAt.After(cutoff) || pinnedAt(row) > 0 {
				rows = append(rows, row)
			}
		}
		if len(page) < daemonPageSize {
			return rows, nil
		}
		last := page[len(page)-1]
		req["updatedBeforeMs"] = strconv.FormatInt(last.UpdatedAt.UnixMilli(), 10)
		req["updatedBeforeSessionId"] = last.SessionID
	}
}

// listDaemonPage makes one ListSessions call.
func listDaemonPage(httpClient *http.Client, req map[string]any) ([]daemonRow, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Post(listSessionsURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cursor daemon ListSessions: HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Sessions []daemonRow `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return nil, err
	}
	return reply.Sessions, nil
}

// daemonSession maps a ListSessions row onto a lazyagent session. The daemon's
// status is the run flag: AWAITING_INPUT is a turn blocked on the user, so it
// counts as running and blocked, the same split Cursorama uses.
func daemonSession(row daemonRow) *model.Session {
	isAwaiting := row.Status == daemonAwaiting
	isRunning := row.Status == daemonRunning || isAwaiting
	session := &model.Session{
		SessionID:    row.SessionID,
		Agent:        "cursor",
		Name:         row.Title,
		Model:        row.RequestedModel.ModelID,
		LastActivity: row.UpdatedAt,
		Running:      isRunning,
		Blocked:      isAwaiting,
		HasRunFlag:   true,
		Status:       model.StatusIdle,
	}
	if isRunning {
		session.Status = model.StatusThinking
	}
	if paths := row.Workspace.WorkspacePaths; len(paths) > 0 {
		session.CWD = paths[0]
	}
	return session
}

// pinnedAt returns when a row was pinned in ms, or 0 when it is not pinned.
func pinnedAt(row daemonRow) int64 {
	at, err := strconv.ParseInt(row.Marks.PinnedAtMs, 10, 64)
	if err != nil {
		return 0
	}
	return at
}

// pinnedIDs returns the ids of pinned rows, oldest pin first (the order
// state.vscdb's cursor/pinnedComposers kept).
func pinnedIDs(rows []daemonRow) []string {
	type pin struct {
		id string
		at int64
	}
	var pins []pin
	for _, row := range rows {
		if at := pinnedAt(row); at > 0 {
			pins = append(pins, pin{row.SessionID, at})
		}
	}
	sort.SliceStable(pins, func(i, j int) bool { return pins[i].at < pins[j].at })
	ids := make([]string, len(pins))
	for i, p := range pins {
		ids[i] = p.id
	}
	return ids
}

// ponytail: pins and the last good list are package state because PinnedIDs
// has no cache handle. One lazyagent process lists one daemon, so that holds;
// pass the cache into PinnedIDs if a second provider instance ever appears.
var (
	daemonMu       sync.Mutex
	daemonPins     []string
	daemonLastGood []*model.Session
	daemonFailing  bool
)

// discoverDaemonSessions lists recent Molten chats from the daemon. On a
// failed call it logs once and returns the last good list, so a daemon restart
// doesn't empty the desk screen and falling back to the frozen state.vscdb
// never passes stale chats off as live.
func discoverDaemonSessions(cache *SessionCache) []*model.Session {
	rows, err := listDaemonSessions(time.Now().Add(-RecentWindow))
	daemonMu.Lock()
	if err != nil {
		if !daemonFailing {
			log.Printf("cursor: daemon ListSessions failed, keeping the last list: %v", err)
		}
		daemonFailing = true
		lastGood := daemonLastGood
		daemonMu.Unlock()
		return lastGood
	}
	if daemonFailing {
		log.Printf("cursor: daemon ListSessions recovered")
	}
	daemonFailing = false
	daemonMu.Unlock()

	sessions := make([]*model.Session, len(rows))
	for i, row := range rows {
		sessions[i] = daemonSession(row)
	}
	sessions = applyGitMeta(cache, sessions)

	daemonMu.Lock()
	daemonPins, daemonLastGood = pinnedIDs(rows), sessions
	daemonMu.Unlock()
	return sessions
}

// daemonPinnedIDs returns the pins from the last good daemon read.
func daemonPinnedIDs() []string {
	daemonMu.Lock()
	defer daemonMu.Unlock()
	return daemonPins
}
