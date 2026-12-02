package cursor

import (
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/illegalstudio/lazyagent/internal/model"
)

func TestEnrichDaemonDetailReadsTranscript(t *testing.T) {
	fakeDaemon(t, nil)
	dir := filepath.Join(daemonDir(), "sessions", "sid")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	blobs := []string{
		`{"role":"system","content":"sys"}`,
		`{"role":"user","content":[{"type":"text","text":"fix it"}]}`,
		`{"role":"assistant","content":[{"type":"tool-call","toolName":"Write","args":{"path":"/a/b.go"}}]}`,
		`{"role":"tool","content":[{"type":"tool-result","result":"ok"}]}`,
		`{"role":"assistant","content":[{"type":"text","text":"done"}]}`,
	}
	for i, blob := range blobs {
		id := []byte(strings.Repeat(string(rune('a'+i)), 32))
		_, err := db.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?), (?, ?)`,
			"agentHost:prompt:"+string(rune('0'+i)), id, "agentKv:blob:"+hex.EncodeToString(id), []byte(blob))
		if err != nil {
			t.Fatal(err)
		}
	}

	session := &model.Session{SessionID: "sid", Agent: "cursor"}
	EnrichDaemonDetail(session)

	if session.UserMessages != 1 || session.AssistantMessages != 1 || session.TotalMessages != 2 {
		t.Fatalf("counts = %d/%d/%d, want 1/1/2", session.UserMessages, session.AssistantMessages, session.TotalMessages)
	}
	if len(session.RecentMessages) != 2 || session.RecentMessages[1].Text != "done" {
		t.Fatalf("RecentMessages = %+v", session.RecentMessages)
	}
	if len(session.RecentTools) != 1 || session.RecentTools[0].Name != "Write" {
		t.Fatalf("RecentTools = %+v", session.RecentTools)
	}
	if session.LastFileWrite != "/a/b.go" {
		t.Fatalf("LastFileWrite = %q", session.LastFileWrite)
	}
}

func TestReadUsedTokensSkipsFramesWithoutTokens(t *testing.T) {
	frame := func(payload string) string {
		header := make([]byte, 5)
		binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
		return string(header) + payload
	}
	for _, tokens := range []string{`131793`, `"131793"`} {
		stream := frame(`{"eventId":"1"}`) + frame(`{"conversationState":{"tokenDetails":{"usedTokens":`+tokens+`}}}`)
		got, err := readUsedTokens(strings.NewReader(stream))
		if err != nil || got != 131793 {
			t.Fatalf("readUsedTokens(%s) = %d, %v, want 131793", tokens, got, err)
		}
	}
}
