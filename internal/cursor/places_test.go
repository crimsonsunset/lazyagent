package cursor

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/illegalstudio/lazyagent/internal/model"
)

// writeHookMap writes one of chat-places.js's maps under home/.cursor.
func writeHookMap(t *testing.T, home, name, body string) {
	t.Helper()
	dir := filepath.Join(home, ".cursor")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestHookTouchedBranches checks Molten chats get touched branches from
// chat-branches.json (newest first), and fall back to the current branch of
// each checkout in chat-places.json when the hook has no branches for them.
func TestHookTouchedBranches(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cwd := t.TempDir()
	runGit(t, cwd, "init", "-b", "main")
	runGit(t, cwd, "commit", "--allow-empty", "-m", "init")
	other := t.TempDir()
	runGit(t, other, "init", "-b", "feat/place")
	runGit(t, other, "commit", "--allow-empty", "-m", "init")

	writeHookMap(t, home, branchesFile, `{"a":{"feat/old":1,"main":2,"feat/new":3}}`)
	writeHookMap(t, home, placesFile, `{"a":{"/ignored":1},"b":{"`+other+`":1}}`)

	sessions := []*model.Session{
		{SessionID: "a", CWD: cwd, LastActivity: time.Now()},
		{SessionID: "b", CWD: cwd, LastActivity: time.Now()},
	}
	got := applyGitMeta(NewSessionCache(), sessions)
	if want := []string{"feat/new", "feat/old"}; !slices.Equal(got[0].TouchedBranches, want) {
		t.Errorf("a touched = %v, want %v (hook branches, newest first, current dropped)", got[0].TouchedBranches, want)
	}
	if want := []string{"feat/place"}; !slices.Equal(got[1].TouchedBranches, want) {
		t.Errorf("b touched = %v, want %v (current branch of its place)", got[1].TouchedBranches, want)
	}
}

// TestHookTouchedBranchesIgnoresBadPlaces checks valid hook branches still load
// when chat-places.json is malformed.
func TestHookTouchedBranchesIgnoresBadPlaces(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cwd := t.TempDir()
	runGit(t, cwd, "init", "-b", "main")
	runGit(t, cwd, "commit", "--allow-empty", "-m", "init")

	writeHookMap(t, home, branchesFile, `{"z":{"feat/from-hook":1}}`)
	dir := filepath.Join(home, ".cursor")
	if err := os.WriteFile(filepath.Join(dir, placesFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	sessions := []*model.Session{{SessionID: "z", CWD: cwd, LastActivity: time.Now()}}
	got := applyGitMeta(NewSessionCache(), sessions)
	if want := []string{"feat/from-hook"}; !slices.Equal(got[0].TouchedBranches, want) {
		t.Errorf("z touched = %v, want %v", got[0].TouchedBranches, want)
	}
}
