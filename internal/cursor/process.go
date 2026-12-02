package cursor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/illegalstudio/lazyagent/internal/model"
	_ "modernc.org/sqlite"
)

// RecentWindow controls how far back we look for sessions. Set from
// config.json "discovery.recent_days" at startup (core.ApplyDiscovery).
var RecentWindow = 30 * 24 * time.Hour

// SessionCache holds per-session cached data and WAL state for invalidation.
type SessionCache struct {
	mu      sync.Mutex
	entries map[string]*cachedSession
	cli     map[string]*cachedCLI

	lastWALMtime time.Time
	lastWALSize  int64
	// Cached composer summaries (cheap to re-fetch).
	composers []composerSummary

	// Git metadata, refreshed on its own schedule (see applyGitMeta).
	gitByCWD      map[string]cachedWorktree
	touchedSrc    touchedSources
	touchedStamp  string
	touchedLoaded bool
	touchedFromDB map[string][]string
	touchedHookBr map[string][]string
	touchedHookPl map[string][]string
	touchedDBHave     bool
	touchedHookBrHave bool
	touchedHookPlHave bool

	// Git lookups made and time spent in them during the current discovery
	// cycle, for LogTimings. Reset at the start of DiscoverSessions.
	gitLookups int
	gitSpent   time.Duration
}

type cachedSession struct {
	bubbleCount int // number of bubbles when last parsed
	session     *model.Session
}

// composerSummary is the lightweight per-session info from composerData.
type composerSummary struct {
	sid        string
	count      int
	lastBubble string // UUID of last bubble
	name       string // chat title shown in Cursor's UI, empty until Cursor names it
}

// NewSessionCache creates an empty Cursor session cache.
func NewSessionCache() *SessionCache {
	return &SessionCache{
		entries:  make(map[string]*cachedSession),
		cli:      make(map[string]*cachedCLI),
		gitByCWD: make(map[string]cachedWorktree),
	}
}

// StateDBDir returns the directory containing state.vscdb for WatchDirs.
func StateDBDir() string {
	p := stateDBPath()
	if p == "" {
		return ""
	}
	return filepath.Dir(p)
}

// LogTimings logs how long each discovery phase took, one line per cycle. Set
// from config.json "discovery.log_timings" at startup (core.ApplyDiscovery).
var LogTimings bool

// DiscoverSessions discovers recent Cursor sessions: IDE chats from the Molten
// agent-host daemon when its socket exists (state.vscdb on older Cursor builds)
// and CLI sessions from ~/.cursor/chats, minus any id already listed as an IDE
// chat. With LogTimings on, it logs the IDE read, the CLI read and the git
// lookups made by either, with the total.
func DiscoverSessions(cache *SessionCache) ([]*model.Session, error) {
	start := time.Now()
	cache.mu.Lock()
	cache.gitLookups, cache.gitSpent = 0, 0
	cache.mu.Unlock()

	var ide []*model.Session
	var err error
	if hasDaemon() {
		ide = discoverDaemonSessions(cache)
	} else {
		ide, err = discoverIDESessions(cache)
	}
	ideDone := time.Now()
	sessions := append([]*model.Session{}, ide...)
	ideIDs := make(map[string]bool, len(ide))
	for _, s := range ide {
		ideIDs[s.SessionID] = true
	}
	for _, s := range DiscoverCLISessions(cache) {
		if !ideIDs[s.SessionID] {
			sessions = append(sessions, s)
		}
	}
	if LogTimings {
		cache.mu.Lock()
		lookups, spent := cache.gitLookups, cache.gitSpent
		cache.mu.Unlock()
		log.Printf("timing discover: total=%s ide=%s cli=%s git=%s git_lookups=%d sessions=%d",
			ms(time.Since(start)), ms(ideDone.Sub(start)), ms(time.Since(ideDone)), ms(spent), lookups, len(sessions))
	}
	return sessions, err
}

// ms formats d in whole milliseconds for timing logs.
func ms(d time.Duration) string {
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// discoverIDESessions discovers recent Cursor IDE chats from state.vscdb.
//
// Strategy:
//  1. Read composerData entries (330ms) to get session IDs + bubble counts + last bubble ID.
//  2. For each session in the recent window, look up last bubble's createdAt (7ms each).
//  3. Only re-parse full bubble data when bubble count changes.
func discoverIDESessions(cache *SessionCache) ([]*model.Session, error) {
	dbPath := stateDBPath()
	if dbPath == "" {
		return nil, nil
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, nil
	}

	// Quick WAL check for fast no-op when nothing changed at all.
	walMtime, walSize := walStats(dbPath)
	cache.mu.Lock()
	noChange := walMtime.Equal(cache.lastWALMtime) && walSize == cache.lastWALSize && len(cache.composers) > 0
	cache.mu.Unlock()

	if noChange {
		return applyGitMeta(cache, cachedResults(cache)), nil
	}

	db, err := sql.Open("sqlite", dbPath+"?mode=ro")
	if err != nil {
		return nil, nil
	}
	defer db.Close()

	// Step 1: Get composer summaries (session ID, bubble count, last bubble ID).
	phaseStart := time.Now()
	composers, err := queryComposers(db)
	if err != nil {
		return nil, nil
	}
	composersTook := time.Since(phaseStart)
	phaseStart = time.Now()
	var stampTook time.Duration

	// Step 2: For each composer, get last bubble timestamp and filter to recent.
	cutoff := time.Now().Add(-RecentWindow)

	var sessions []*model.Session
	hasPartialRead := false

	for _, c := range composers {
		if c.count == 0 || c.lastBubble == "" {
			continue
		}

		stampStart := time.Now()
		lastAt := getExactBubbleTimestamp(db, c.sid, c.lastBubble)
		stampTook += time.Since(stampStart)
		if lastAt.IsZero() || !lastAt.After(cutoff) {
			continue
		}

		// Check if we have a cached session with the same bubble count.
		cache.mu.Lock()
		if cached, ok := cache.entries[c.sid]; ok && cached.bubbleCount == c.count {
			if cached.session.LastActivity.Equal(lastAt) && cached.session.Name == c.name {
				sessions = append(sessions, cached.session)
			} else {
				// Timestamp or title (a rename) changed — clone to avoid mutating a pointer shared with the manager.
				clone := *cached.session
				clone.LastActivity = lastAt
				clone.Name = c.name
				cached.session = &clone
				sessions = append(sessions, &clone)
			}
			cache.mu.Unlock()
			continue
		}
		cache.mu.Unlock()

		// Need to (re-)parse this session's bubbles.
		session := &model.Session{
			SessionID:     c.sid,
			Name:          c.name,
			Agent:         "cursor",
			LastActivity:  lastAt,
			TotalMessages: c.count,
		}
		buildErr := buildStateSession(db, c.sid, session)

		session.TotalMessages = session.UserMessages + session.AssistantMessages
		if session.TotalMessages == 0 {
			session.TotalMessages = c.count
		}

		sessions = append(sessions, session)

		if buildErr != nil {
			// Partial read: show what we have but retry next poll instead of caching it.
			hasPartialRead = true
			continue
		}
		cache.mu.Lock()
		cache.entries[c.sid] = &cachedSession{bubbleCount: c.count, session: session}
		cache.mu.Unlock()
	}

	loopTook := time.Since(phaseStart)
	phaseStart = time.Now()
	flags, flagErr := queryHeaderFlags(db)
	if LogTimings {
		log.Printf("timing ide: composers=%s loop=%s (timestamps=%s composers=%d) flags=%s",
			ms(composersTook), ms(loopTook), ms(stampTook), len(composers), ms(time.Since(phaseStart)))
	}
	if flagErr != nil {
		hasPartialRead = true
	} else {
		sessions = applyHeaderFlags(cache, sessions, flags)
	}

	// Prune stale cache entries not present in current results.
	activeIDs := make(map[string]struct{}, len(sessions))
	for _, s := range sessions {
		activeIDs[s.SessionID] = struct{}{}
	}
	cache.mu.Lock()
	for id := range cache.entries {
		if _, ok := activeIDs[id]; !ok {
			delete(cache.entries, id)
		}
	}
	if hasPartialRead {
		// Zero WAL state so the next poll skips the no-change fast path and retries.
		cache.lastWALMtime, cache.lastWALSize = time.Time{}, 0
	} else {
		cache.lastWALMtime = walMtime
		cache.lastWALSize = walSize
	}
	cache.composers = composers
	cache.mu.Unlock()

	return applyGitMeta(cache, sessions), nil
}

// headerFlags is a chat's live state from its composer header.
type headerFlags struct {
	running bool // unfinishedRunAt: Cursor sets it when a run starts, clears it when the run ends
	blocked bool // hasBlockingPendingActions or hasPendingPlan: the chat waits on the user (orange dot)
}

// queryHeaderFlags returns the IDE chats with a turn in flight or waiting on
// the user, keyed by id. Returns a nil map when the table is missing (older
// Cursor builds) and an error when the read fails, so the caller can retry next poll.
func queryHeaderFlags(db *sql.DB) (map[string]headerFlags, error) {
	hasHeaders, err := hasComposerHeaders(db)
	if err != nil || !hasHeaders {
		return nil, err
	}
	flags := map[string]headerFlags{}
	rows, err := db.Query(`SELECT composerId,
			json_extract(value, '$.unfinishedRunAt') IS NOT NULL,
			coalesce(json_extract(value, '$.hasBlockingPendingActions'), 0) = 1
				OR coalesce(json_extract(value, '$.hasPendingPlan'), 0) = 1
		FROM composerHeaders
		WHERE json_extract(value, '$.unfinishedRunAt') IS NOT NULL
		   OR json_extract(value, '$.hasBlockingPendingActions') = 1
		   OR json_extract(value, '$.hasPendingPlan') = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var f headerFlags
		if err := rows.Scan(&sid, &f.running, &f.blocked); err != nil {
			return nil, err
		}
		flags[sid] = f
	}
	return flags, rows.Err()
}

// applyHeaderFlags sets Running and Blocked from the header flags, cloning any
// session that changed so a pointer shared with the manager is never mutated.
// When the header table exists it is the source of truth for "waits on you"
// and for "turn in flight" (HasRunFlag), so a turn that simply ended reads as
// idle right away. A nil map (older Cursor builds) keeps the last-bubble
// status and the timestamp heuristics as is.
func applyHeaderFlags(cache *SessionCache, sessions []*model.Session, flags map[string]headerFlags) []*model.Session {
	hasRunFlag := flags != nil
	for i, s := range sessions {
		f := flags[s.SessionID]
		status := s.Status
		if hasRunFlag && status == model.StatusWaitingForUser {
			status = model.StatusIdle
		}
		if s.Running == f.running && s.Blocked == f.blocked && s.Status == status && s.HasRunFlag == hasRunFlag {
			continue
		}
		clone := *s
		clone.Running, clone.Blocked, clone.Status, clone.HasRunFlag = f.running, f.blocked, status, hasRunFlag
		sessions[i] = &clone
		cache.replace(&clone)
	}
	return sessions
}

func cachedResults(cache *SessionCache) []*model.Session {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cutoff := time.Now().Add(-RecentWindow)
	var sessions []*model.Session
	for _, c := range cache.entries {
		if c.session.LastActivity.After(cutoff) {
			sessions = append(sessions, c.session)
		}
	}
	return sessions
}

// walStats returns the WAL file's mtime and size for cache invalidation.
func walStats(dbPath string) (time.Time, int64) {
	info, err := os.Stat(dbPath + "-wal")
	if err != nil {
		// No WAL — fall back to main DB.
		if info, err := os.Stat(dbPath); err == nil {
			return info.ModTime(), info.Size()
		}
		return time.Time{}, 0
	}
	return info.ModTime(), info.Size()
}

// convHeader is one entry of a composer's ordered bubble list.
type convHeader struct {
	BubbleID string `json:"bubbleId"`
	Type     int    `json:"type"`
}

// chunkedHeaderKey returns the key of a composer's header chunk. Newer Cursor
// builds no longer inline fullConversationHeadersOnly in composerData; the
// headers live in composerConvHeaders:<sid>:<6-digit chunk> keys, each a JSON
// array, described by composerData.headerLog.
func chunkedHeaderKey(sid string, chunk int) string {
	return fmt.Sprintf("composerConvHeaders:%s:%06d", sid, chunk)
}

// composerColumns is the per-chat summary read from a composerData value.
const composerColumns = `
		SELECT json_extract(d.value, '$.composerId'),
		       json_array_length(json_extract(d.value, '$.fullConversationHeadersOnly')),
		       json_extract(d.value, '$.fullConversationHeadersOnly[#-1].bubbleId'),
		       json_extract(d.value, '$.headerLog.count'),
		       json_extract(d.value, '$.headerLog.chunkCount'),
		       json_extract(d.value, '$.lastUpdatedAt'),
		       json_extract(d.value, '$.name')`

// composersViaHeadersSQL parses composerData only for the chats the
// composerHeaders index lists as recently updated. A full scan parses every
// composerData row (about 3,000 and 155 MB on a long-lived install) on each
// database change, which cost 2 to 5s per cycle (#114, #115).
const composersViaHeadersSQL = composerColumns + `
		FROM composerHeaders h
		JOIN cursorDiskKV d ON d.key = 'composerData:' || h.composerId
		WHERE h.lastUpdatedAt >= ? AND COALESCE(h.isSubagent, 0) = 0
		  AND json_extract(d.value, '$.subagentInfo') IS NULL`

// composersFullScanSQL is the fallback for Cursor builds without composerHeaders.
const composersFullScanSQL = composerColumns + `
		FROM cursorDiskKV d
		WHERE d.key >= 'composerData:' AND d.key < 'composerData;'
		  AND json_extract(d.value, '$.subagentInfo') IS NULL`

// hasComposerHeaders reports whether the composerHeaders table exists.
func hasComposerHeaders(db *sql.DB) (bool, error) {
	var tables int
	err := db.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'composerHeaders'`).Scan(&tables)
	return tables > 0, err
}

// queryComposers reads composerData entries to get session summaries.
// Subagent chats (subagentInfo set) are skipped: they are spawned by a parent chat.
// Uses json_extract on the last element of fullConversationHeadersOnly and
// falls back to the chunked composerConvHeaders keys for recently updated
// composers whose inline list is empty or absent. Only chats updated within
// RecentWindow are read when composerHeaders exists.
func queryComposers(db *sql.DB) ([]composerSummary, error) {
	cutoffMs := time.Now().Add(-RecentWindow).UnixMilli()
	hasHeaders, err := hasComposerHeaders(db)
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	if hasHeaders {
		rows, err = db.Query(composersViaHeadersSQL, cutoffMs)
	} else {
		rows, err = db.Query(composersFullScanSQL)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type chunkedComposer struct {
		sid        string
		name       string
		count      int
		chunkCount int
	}
	var result []composerSummary
	var chunked []chunkedComposer
	for rows.Next() {
		var c composerSummary
		var lastBubble, name *string
		var inlineCount, logCount, chunkCount, updatedMs *int64
		if err := rows.Scan(&c.sid, &inlineCount, &lastBubble, &logCount, &chunkCount, &updatedMs, &name); err != nil {
			continue
		}
		if inlineCount != nil {
			c.count = int(*inlineCount)
		}
		if lastBubble != nil {
			c.lastBubble = *lastBubble
		}
		if name != nil {
			c.name = *name
		}
		isRecentChunked := c.count == 0 && logCount != nil && chunkCount != nil && *chunkCount > 0 &&
			updatedMs != nil && *updatedMs >= cutoffMs
		if isRecentChunked {
			chunked = append(chunked, chunkedComposer{c.sid, c.name, int(*logCount), int(*chunkCount)})
			continue
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Resolved after the main cursor is drained so we never run nested queries on it.
	for _, cc := range chunked {
		var lastBubble *string
		err := db.QueryRow("SELECT json_extract(value, '$[#-1].bubbleId') FROM cursorDiskKV WHERE key = ?",
			chunkedHeaderKey(cc.sid, cc.chunkCount-1)).Scan(&lastBubble)
		if err != nil || lastBubble == nil {
			continue
		}
		result = append(result, composerSummary{sid: cc.sid, name: cc.name, count: cc.count, lastBubble: *lastBubble})
	}
	return result, nil
}

// loadHeaders returns a composer's ordered bubble headers, from the inline
// fullConversationHeadersOnly list or the chunked keys when it is empty.
// A non-nil error means a chunk was unreadable: the headers returned are the
// chunks read so far and the result must not be cached.
func loadHeaders(db *sql.DB, sid, composerJSON string) ([]convHeader, error) {
	var composer struct {
		Headers   []convHeader `json:"fullConversationHeadersOnly"`
		HeaderLog struct {
			ChunkCount int `json:"chunkCount"`
		} `json:"headerLog"`
	}
	if err := json.Unmarshal([]byte(composerJSON), &composer); err != nil {
		return nil, err
	}
	if len(composer.Headers) > 0 {
		return composer.Headers, nil
	}

	if composer.HeaderLog.ChunkCount <= 0 {
		return nil, nil
	}
	// One indexed range scan bounds the work by stored chunks, even if the
	// declared count is corrupt. Key order preserves the readable prefix.
	rows, err := db.Query(
		"SELECT key, value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key",
		chunkedHeaderKey(sid, 0), "composerConvHeaders:"+sid+";",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var headers []convHeader
	i := 0
	for i < composer.HeaderLog.ChunkCount && rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return headers, fmt.Errorf("read header chunk %d: %w", i, err)
		}
		if key != chunkedHeaderKey(sid, i) {
			return headers, fmt.Errorf("read header chunk %d: %w", i, sql.ErrNoRows)
		}
		var chunk []convHeader
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			return headers, fmt.Errorf("parse header chunk %d: %w", i, err)
		}
		headers = append(headers, chunk...)
		i++
	}
	if err := rows.Err(); err != nil {
		return headers, err
	}
	if i < composer.HeaderLog.ChunkCount {
		return headers, fmt.Errorf("read header chunk %d: %w", i, sql.ErrNoRows)
	}
	return headers, nil
}

// getExactBubbleTimestamp looks up a specific bubble's createdAt by exact key.
func getExactBubbleTimestamp(db *sql.DB, sid, bubbleID string) time.Time {
	key := "bubbleId:" + sid + ":" + bubbleID
	var raw *string
	if err := db.QueryRow("SELECT json_extract(value, '$.createdAt') FROM cursorDiskKV WHERE key = ?", key).Scan(&raw); err != nil || raw == nil {
		return time.Time{}
	}
	return parseISO(*raw)
}

func parseISO(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, _ = time.Parse("2006-01-02T15:04:05.000Z", s)
	}
	return t
}

// buildStateSession populates session details from state.vscdb bubbleId entries.
// Reads bubbles in the order specified by composerData headers.
// Returns an error when the conversation headers could not be fully read, in
// which case the session is partial and must not be cached.
func buildStateSession(db *sql.DB, sid string, session *model.Session) error {
	// Get the bubble order from composerData.
	var composerJSON string
	err := db.QueryRow(
		"SELECT value FROM cursorDiskKV WHERE key = ?",
		"composerData:"+sid,
	).Scan(&composerJSON)
	if err != nil {
		return nil
	}

	headers, headerErr := loadHeaders(db, sid, composerJSON)
	if len(headers) == 0 {
		return headerErr
	}

	// Newer Cursor builds drop workspaceUris from bubbles; the composer carries the workspace instead.
	// Only used when no bubble names a workspace, so legacy bubble paths keep precedence.
	var workspace struct {
		Identifier struct {
			URI struct {
				FSPath string `json:"fsPath"`
			} `json:"uri"`
		} `json:"workspaceIdentifier"`
	}
	_ = json.Unmarshal([]byte(composerJSON), &workspace)
	composerCWD := workspace.Identifier.URI.FSPath

	// Batch-fetch all bubbles for this session in one query.
	bubbleMap := fetchBubbles(db, sid)
	if len(bubbleMap) == 0 {
		return headerErr
	}

	var recentTools []model.ToolCall
	var recentMessages []model.ConversationMessage
	var lastBubbleType int
	var lastHadTool bool
	var fileURIs []string

	for _, header := range headers {
		raw, ok := bubbleMap[header.BubbleID]
		if !ok {
			continue
		}

		var bubble bubbleData
		if err := json.Unmarshal([]byte(raw), &bubble); err != nil {
			continue
		}

		lastBubbleType = bubble.Type
		lastHadTool = false

		var ts time.Time
		if bubble.CreatedAt != "" {
			ts = parseISO(bubble.CreatedAt)
		}

		if !ts.IsZero() {
			session.EntryTimestamps = append(session.EntryTimestamps, ts)
			if len(session.EntryTimestamps) > 500 {
				session.EntryTimestamps = session.EntryTimestamps[len(session.EntryTimestamps)-500:]
			}
		}

		// Extract workspace URI.
		if session.CWD == "" && len(bubble.WorkspaceUris) > 0 {
			if decoded, err := url.PathUnescape(strings.TrimPrefix(bubble.WorkspaceUris[0], "file://")); err == nil {
				session.CWD = decoded
			}
		}

		// Collect file URIs for CWD inference.
		if session.CWD == "" && len(fileURIs) < 10 {
			collectFileURIs(raw, &fileURIs)
		}

		// Token counting.
		session.InputTokens += bubble.TokenCount.InputTokens
		session.OutputTokens += bubble.TokenCount.OutputTokens

		switch bubble.Type {
		case 1: // user
			session.UserMessages++
			if bubble.Text != "" {
				recentMessages = append(recentMessages, model.ConversationMessage{
					Role: "user", Text: model.Truncate(bubble.Text, model.MessageChars), Timestamp: ts,
				})
			}
		case 2: // assistant / tool result
			if bubble.ToolFormerData.Name != "" {
				toolName := normalizeToolName(bubble.ToolFormerData.Name)
				recentTools = append(recentTools, model.ToolCall{Name: toolName, Timestamp: ts})
				lastHadTool = true
			} else if bubble.Text != "" {
				session.AssistantMessages++
				recentMessages = append(recentMessages, model.ConversationMessage{
					Role: "assistant", Text: model.Truncate(bubble.Text, model.MessageChars), Timestamp: ts,
				})
			}
		}

		if len(recentTools) > 40 {
			recentTools = recentTools[len(recentTools)-20:]
		}
		if len(recentMessages) > 20 {
			recentMessages = recentMessages[len(recentMessages)-10:]
		}
	}

	if session.CWD == "" {
		session.CWD = composerCWD
	}

	// Infer CWD from file URIs if not set.
	if session.CWD == "" && len(fileURIs) > 0 {
		session.CWD = inferWorkspace(fileURIs)
	}

	if len(recentTools) > 20 {
		recentTools = recentTools[len(recentTools)-20:]
	}
	session.RecentTools = recentTools

	if len(recentMessages) > 10 {
		recentMessages = recentMessages[len(recentMessages)-10:]
	}
	session.RecentMessages = recentMessages

	session.Status = determineBubbleStatus(lastBubbleType, lastHadTool)
	if session.Status == model.StatusExecutingTool && len(recentTools) > 0 {
		session.CurrentTool = recentTools[len(recentTools)-1].Name
	}
	return headerErr
}

// fetchBubbles fetches all bubble values for a session in a single query.
// Returns a map of bubbleID → raw JSON value.
// Uses a key range instead of LIKE: LIKE is case-insensitive in SQLite, so it
// cannot use the key index and scans the whole table (minutes on a multi-GB
// state.vscdb). ';' is the character after ':'.
func fetchBubbles(db *sql.DB, sid string) map[string]string {
	prefix := "bubbleId:" + sid + ":"
	rows, err := db.Query(
		"SELECT key, value FROM cursorDiskKV WHERE key >= ? AND key < ?",
		prefix, "bubbleId:"+sid+";",
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	result := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			continue
		}
		bubbleID := strings.TrimPrefix(key, prefix)
		result[bubbleID] = value
	}
	return result
}

// fileURIRe matches file:///path URIs in JSON strings.
var fileURIRe = regexp.MustCompile(`file:///[^\s"\\]+`)

// collectFileURIs extracts file:// URIs from raw JSON for workspace inference.
func collectFileURIs(raw string, uris *[]string) {
	matches := fileURIRe.FindAllString(raw, 5)
	for _, m := range matches {
		decoded, err := url.PathUnescape(strings.TrimPrefix(m, "file://"))
		if err == nil {
			*uris = append(*uris, decoded)
		}
	}
}

// inferWorkspace finds a project root from collected file paths.
func inferWorkspace(paths []string) string {
	if len(paths) == 0 {
		return ""
	}

	dirSet := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		dirSet[filepath.Dir(p)] = struct{}{}
	}
	var dirs []string
	for d := range dirSet {
		dirs = append(dirs, d)
	}

	if len(dirs) == 1 {
		return findProjectRoot(dirs[0] + "/dummy")
	}

	parts := strings.Split(dirs[0], "/")
	for _, p := range dirs[1:] {
		pp := strings.Split(p, "/")
		n := len(parts)
		if len(pp) < n {
			n = len(pp)
		}
		for i := 0; i < n; i++ {
			if parts[i] != pp[i] {
				parts = parts[:i]
				break
			}
		}
		if len(parts) > n {
			parts = parts[:n]
		}
	}
	result := strings.Join(parts, "/")
	if len(strings.Split(result, "/")) < 4 {
		return ""
	}
	if root := findProjectRoot(result + "/dummy"); root != "" {
		return root
	}
	return result
}

// findProjectRoot walks up from a path looking for a project root.
func findProjectRoot(path string) string {
	dir := filepath.Dir(path)
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		for _, marker := range []string{".git", "package.json", "go.mod", "Cargo.toml", "pyproject.toml"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir
			}
		}
		dir = parent
		if len(strings.Split(dir, "/")) < 4 {
			return ""
		}
	}
}

func determineBubbleStatus(lastType int, lastHadTool bool) model.SessionStatus {
	switch lastType {
	case 1:
		return model.StatusThinking
	case 2:
		if lastHadTool {
			return model.StatusExecutingTool
		}
		return model.StatusWaitingForUser
	}
	return model.StatusUnknown
}

func normalizeToolName(name string) string {
	switch name {
	case "Shell", "run_terminal_command_v2":
		return "Bash"
	case "read_file", "Read_file_v2", "read_file_v2":
		return "Read"
	case "edit_file", "Edit_file_v2", "edit_file_v2":
		return "Edit"
	case "write_to_file", "Write_to_file_v2":
		return "Write"
	case "Glob", "glob", "Glob_file_search", "glob_file_search":
		return "Glob"
	case "Grep", "grep", "Grep_search", "ripgrep_raw_search":
		return "Grep"
	case "codebase_search", "Codebase_search":
		return "Grep"
	case "web_search":
		return "WebSearch"
	case "web_fetch":
		return "WebFetch"
	case "task_v2":
		return "Agent"
	default:
		if len(name) > 0 {
			return strings.ToUpper(name[:1]) + name[1:]
		}
		return name
	}
}
