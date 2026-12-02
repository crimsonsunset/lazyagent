package cursor

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

// Molten keeps no per-chat branch history, so touched branches for Molten
// chats come from cursor-config's chat-places.js hook (fellowship#258). After
// each Shell call and file edit it stamps, per chat id, every checkout the chat
// touched (chat-places.json) and each checkout's branch (chat-branches.json),
// both as chat id → key → last touch ms.

const (
	placesFile   = "chat-places.json"
	branchesFile = "chat-branches.json"
)

// hookMapPath returns ~/.cursor/<name>, or "" when the home directory cannot be
// resolved.
func hookMapPath(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cursor", name)
}

// readHookMap reads one of the hook's maps as chat id → keys, most recently
// touched first. A missing file is a valid empty result; an unreadable or
// malformed one returns an error so the caller keeps its last good map.
func readHookMap(path string) (map[string][]string, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var stamps map[string]map[string]int64
	if err := json.Unmarshal(raw, &stamps); err != nil {
		return nil, err
	}
	result := make(map[string][]string, len(stamps))
	for id, touched := range stamps {
		keys := make([]string, 0, len(touched))
		for key := range touched {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if touched[keys[i]] != touched[keys[j]] {
				return touched[keys[i]] > touched[keys[j]]
			}
			return keys[i] < keys[j]
		})
		result[id] = keys
	}
	return result, nil
}

// touchedSources is every chat's touched branches plus, for chats the hook has
// places but no branches for (touched before the hook recorded branches), the
// checkouts to read current branches from.
type touchedSources struct {
	branches map[string][]string
	places   map[string][]string
}

// readTouchedSources merges conversation-search.db (pre-Molten chats) with the
// hook's branch map, and keeps the hook's places for chats with no branches.
func readTouchedSources() (touchedSources, error) {
	fromDB, err := touchedBranches()
	if err != nil {
		return touchedSources{}, err
	}
	fromHook, err := readHookMap(hookMapPath(branchesFile))
	if err != nil {
		return touchedSources{}, err
	}
	places, err := readHookMap(hookMapPath(placesFile))
	if err != nil {
		return touchedSources{}, err
	}

	branches := make(map[string][]string, len(fromDB)+len(fromHook))
	for id, list := range fromDB {
		branches[id] = list
	}
	for id, list := range fromHook {
		branches[id] = appendUnique(branches[id], list...)
	}
	for id := range places {
		if len(branches[id]) > 0 {
			delete(places, id)
		}
	}
	return touchedSources{branches: branches, places: places}, nil
}

// appendUnique appends each item to list unless list already holds it.
func appendUnique(list []string, items ...string) []string {
	for _, item := range items {
		if item != "" && !slices.Contains(list, item) {
			list = append(list, item)
		}
	}
	return list
}
