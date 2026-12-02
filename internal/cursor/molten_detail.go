package cursor

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"

	"github.com/illegalstudio/lazyagent/internal/model"
)

const (
	attachSessionURL = "http://daemon/agent.v1.AgentHostService/AttachSession"
	detailMessages   = 10
	detailTools      = 20
)

// promptMessage is one transcript message stored in a session's sqlite blobs.
// Content is a plain string for system turns and a list of parts otherwise.
type promptMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type promptPart struct {
	Type     string         `json:"type"`
	Text     string         `json:"text"`
	ToolName string         `json:"toolName"`
	Args     map[string]any `json:"args"`
}

// EnrichDaemonDetail fills messages, tool calls, counts and the context token
// count of a Molten chat. ListSessions has none of that, so it is read on
// demand for the one chat being opened. A missing daemon or session leaves the
// session as listed. Partial results are kept when only the token call fails.
func EnrichDaemonDetail(session *model.Session) {
	if !hasDaemon() || session.Agent != "cursor" || session.CLI {
		return
	}
	if err := fillTranscript(session); err != nil {
		return
	}
	if used, err := daemonUsedTokens(session.SessionID); err == nil {
		session.InputTokens = used
	}
}

// fillTranscript reads the ordered prompt rows of session.sqlite (read-only),
// resolves each to its message blob, and maps them onto the session.
func fillTranscript(session *model.Session) error {
	dbPath := filepath.Join(daemonDir(), "sessions", session.SessionID, "session.sqlite")
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro"}).String())
	if err != nil {
		return err
	}
	defer db.Close()

	rows, err := db.Query(`SELECT b.value FROM cursorDiskKV p
		JOIN cursorDiskKV b ON b.key = 'agentKv:blob:' || lower(hex(p.value))
		WHERE p.key LIKE 'agentHost:prompt:%' ORDER BY p.key`)
	if err != nil {
		return err
	}
	defer rows.Close()

	var messages []model.ConversationMessage
	var tools []model.ToolCall
	var userMessages, assistantMessages int
	var lastFileWrite string
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		applyPromptMessage(raw, &messages, &tools, &userMessages, &assistantMessages, &lastFileWrite)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	session.RecentMessages = lastN(messages, detailMessages)
	session.RecentTools = lastN(tools, detailTools)
	session.UserMessages = userMessages
	session.AssistantMessages = assistantMessages
	session.TotalMessages = userMessages + assistantMessages
	if lastFileWrite != "" {
		session.LastFileWrite = lastFileWrite
	}
	return nil
}

// applyPromptMessage folds one stored message into counters and the running
// message and tool lists. System prompts, tool results and messages that are
// not JSON (the first user turn can be plain context) are skipped.
func applyPromptMessage(raw []byte, messages *[]model.ConversationMessage, tools *[]model.ToolCall, userMessages, assistantMessages *int, lastFileWrite *string) {
	var msg promptMessage
	if json.Unmarshal(raw, &msg) != nil || (msg.Role != "user" && msg.Role != "assistant") {
		return
	}
	var parts []promptPart
	if json.Unmarshal(msg.Content, &parts) != nil {
		return
	}
	text := ""
	for _, part := range parts {
		switch part.Type {
		case "text":
			if text == "" {
				text = part.Text
			}
		case "tool-call":
			*tools = append(*tools, model.ToolCall{Name: normalizeToolName(part.ToolName)})
			if path := writtenPath(part); path != "" {
				*lastFileWrite = path
			}
		}
	}
	if text == "" {
		return
	}
	if msg.Role == "user" {
		*userMessages++
	} else {
		*assistantMessages++
	}
	*messages = append(*messages, model.ConversationMessage{Role: msg.Role, Text: model.Truncate(text, model.MessageChars)})
}

// writtenPath returns the file a Write/StrReplace-style tool call targets.
func writtenPath(part promptPart) string {
	switch part.ToolName {
	case "Write", "StrReplace", "EditNotebook":
		path, _ := part.Args["path"].(string)
		return path
	}
	return ""
}

// lastN returns the last n items of items.
func lastN[T any](items []T, n int) []T {
	if len(items) <= n {
		return items
	}
	return items[len(items)-n:]
}

// daemonUsedTokens asks AttachSession for the chat's current context size.
// The stream's first frame carries conversationState.tokenDetails, so the
// request is cancelled after reading it.
func daemonUsedTokens(sessionID string) (int, error) {
	body, err := json.Marshal(map[string]string{"sessionId": sessionID})
	if err != nil {
		return 0, err
	}
	envelope := make([]byte, 5, 5+len(body))
	binary.BigEndian.PutUint32(envelope[1:], uint32(len(body)))
	envelope = append(envelope, body...)

	ctx, cancel := context.WithTimeout(context.Background(), daemonTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, attachSessionURL, bytes.NewReader(envelope))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/connect+json")
	resp, err := daemonClient(daemonSocket()).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("cursor daemon AttachSession: HTTP %d", resp.StatusCode)
	}
	return readUsedTokens(resp.Body)
}

// readUsedTokens scans Connect frames until one has tokenDetails.usedTokens.
func readUsedTokens(r io.Reader) (int, error) {
	for {
		var header [5]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return 0, err
		}
		frame := make([]byte, binary.BigEndian.Uint32(header[1:]))
		if _, err := io.ReadFull(r, frame); err != nil {
			return 0, err
		}
		var event struct {
			ConversationState struct {
				TokenDetails struct {
					UsedTokens json.Number `json:"usedTokens"`
				} `json:"tokenDetails"`
			} `json:"conversationState"`
		}
		if json.Unmarshal(frame, &event) != nil {
			continue
		}
		if used, err := event.ConversationState.TokenDetails.UsedTokens.Int64(); err == nil {
			return int(used), nil
		}
	}
}
