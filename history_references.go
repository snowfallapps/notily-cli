package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type historyRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type historyState struct {
	namedRef
	Deleted bool `json:"deleted"`
}

func historyLabel(name string, state historyState) string {
	if state.Name != "" {
		name = state.Name
	}
	if state.Deleted {
		name += " (deleted)"
	}
	return name
}

func historyDeliveryRef(deliveries []localDelivery, value string) endpointRef {
	for _, target := range deliveries {
		if strings.EqualFold(value, target.ID) {
			return target.endpointRef
		}
	}
	var match endpointRef
	for _, target := range deliveries {
		if strings.EqualFold(value, target.Name) {
			if match.ID != "" && match.ID != target.ID {
				return endpointRef{}
			}
			match = target.endpointRef
		}
	}
	return match
}

func sentHistoryRefs(message *sentMessage) []historyRef {
	if len(message.TargetRefs) == len(message.Targets) {
		return message.TargetRefs
	}
	refs := make([]historyRef, len(message.Targets))
	for i, name := range message.Targets {
		if !strings.HasPrefix(name, "#") {
			refs[i] = historyRef{Kind: "endpoint", ID: historyDeliveryRef(message.To, name).ID}
		}
	}
	return refs
}

func rowHistoryRefs(row historyRow) []historyRef {
	refs := []historyRef{{Kind: "endpoint", ID: row.fromID}}
	if row.sent != nil {
		refs = append(refs, sentHistoryRefs(row.sent)...)
		for _, target := range row.sent.To {
			refs = append(refs, historyRef{Kind: "endpoint", ID: target.ID})
		}
	} else {
		refs = append(refs, historyRef{Kind: "endpoint", ID: row.toID})
		for _, topic := range row.topics {
			refs = append(refs, historyRef{Kind: "topic", ID: topic.ID})
		}
	}
	return refs
}

// The event inbox and sent receipts are historical records consumed by hooks,
// follow, retry and scripts. Keep those unchanged. Store one latest observed
// display reference per actual history ID separately, under the same device's
// history directory so clear/deleted-endpoint cleanup removes it as well.
type cachedHistoryRef struct {
	Name       string    `json:"name"`
	Deleted    bool      `json:"deleted"`
	ObservedAt time.Time `json:"observed_at"`
}
type cachedHistoryRefs map[string]map[string]cachedHistoryRef

func historyRefKey(ref historyRef) string { return ref.Kind + ":" + strings.ToLower(ref.ID) }
func historyRefCachePath(settingsPath string) string {
	return filepath.Join(sentDirectory(settingsPath), "references.cache")
}

func loadHistoryRefCache(path string) cachedHistoryRefs {
	cache := make(cachedHistoryRefs)
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &cache) != nil || cache == nil {
		return make(cachedHistoryRefs)
	}
	return cache
}

func messageHistoryStates(ctx context.Context, client profile, inbox, generation, settingsPath string, rows []historyRow) map[string]map[historyRef]historyState {
	byWorkspace := make(map[string][]historyRef)
	for _, row := range rows {
		byWorkspace[row.workspaceID] = append(byWorkspace[row.workspaceID], rowHistoryRefs(row)...)
	}
	return resolveHistoryStates(ctx, client, inbox, generation, settingsPath, byWorkspace)
}

func resolveHistoryStates(ctx context.Context, client profile, inbox, generation, settingsPath string, byWorkspace map[string][]historyRef) map[string]map[historyRef]historyState {
	observed := time.Now().UTC()
	states := make(map[string]map[historyRef]historyState, len(byWorkspace))
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for workspace, refs := range byWorkspace {
		states[workspace] = fetchHistoryStates(ctx, client, workspace, refs)
	}
	unlock, err := lockInbox(inbox)
	if err != nil {
		return states
	}
	defer unlock()
	current, err := inboxGeneration(inbox)
	if err != nil || current != generation {
		return states
	} // clear must never resurrect a reference cache
	path := historyRefCachePath(settingsPath)
	cache := loadHistoryRefCache(path)
	changed := false
	for workspace, refs := range byWorkspace {
		if workspace == "" {
			continue
		}
		for _, ref := range refs {
			if !endpointUUID.MatchString(ref.ID) || (ref.Kind != "endpoint" && ref.Kind != "topic") {
				continue
			}
			key := historyRefKey(ref)
			old, ok := cache[workspace][key]
			fresh, found := states[workspace][ref]
			// A delayed command cannot undo a newer lookup; deletion is final.
			if found && (fresh.Name != "" || fresh.Deleted && ok) && (!ok || !old.Deleted && !old.ObservedAt.After(observed)) {
				if cache[workspace] == nil {
					cache[workspace] = make(map[string]cachedHistoryRef)
				}
				name := fresh.Name
				// Deleted endpoints can lose their workspace display alias on
				// the server. Preserve the last known scoped name in that case.
				if ok && fresh.Deleted && (ref.Kind == "endpoint" || name == "") {
					name = old.Name
				}
				old = cachedHistoryRef{Name: name, Deleted: fresh.Deleted, ObservedAt: observed}
				cache[workspace][key] = old
				changed = true
				ok = true
			}
			if ok && old.Name != "" {
				if states[workspace] == nil {
					states[workspace] = make(map[historyRef]historyState)
				}
				states[workspace][ref] = historyState{namedRef: namedRef{ID: ref.ID, Name: old.Name}, Deleted: old.Deleted}
			}
		}
	}
	// Cache writes are best effort; failure cannot block reading local messages.
	if changed {
		_ = saveJSON(path, cache)
	}
	return states
}

// Resolve exactly the labels printed in the history row. Search uses the same
// current names and stable IDs, not obsolete display snapshots.
func historyRouteName(name string, ref historyRef, states map[historyRef]historyState) string {
	name = historyLabel(name, states[ref])
	if ref.Kind == "topic" {
		name = "#" + strings.TrimPrefix(name, "#")
	}
	return name
}

func historyMatches(row historyRow, states map[historyRef]historyState, query string) bool {
	if query == "" {
		return true
	}
	values := []string{row.id, row.title, row.content, row.fromID, row.toID, historyRouteName(row.from, historyRef{Kind: "endpoint", ID: row.fromID}, states)}
	if row.sent != nil {
		for i, ref := range sentHistoryRefs(row.sent) {
			values = append(values, ref.ID, historyRouteName(row.sent.Targets[i], ref, states))
		}
		for _, target := range row.sent.To {
			values = append(values, target.ID, historyRouteName(target.Name, historyRef{Kind: "endpoint", ID: target.ID}, states))
		}
	} else {
		values = append(values, historyRouteName(row.to, historyRef{Kind: "endpoint", ID: row.toID}, states))
		for _, topic := range row.topics {
			name := topic.Name
			if name == "" {
				name = topic.ID
			}
			values = append(values, topic.ID, historyRouteName(name, historyRef{Kind: "topic", ID: topic.ID}, states))
		}
	}
	return strings.Contains(strings.ToLower(strings.Join(values, " ")), query)
}

func logHistoryStates(ctx context.Context, client profile, workspaceID string, entries []sharedLogEntry) map[historyRef]historyState {
	var refs []historyRef
	for _, entry := range entries {
		refs = append(refs, historyRef{Kind: "endpoint", ID: entry.SenderID}, historyRef{Kind: entry.Target.Kind, ID: entry.Target.ID})
		for _, id := range entry.TopicIDs {
			refs = append(refs, historyRef{Kind: "topic", ID: id})
		}
	}
	return fetchHistoryStates(ctx, client, workspaceID, refs)
}

func fetchHistoryStates(ctx context.Context, client profile, workspaceID string, refs []historyRef) map[historyRef]historyState {
	if workspaceID == "" {
		return nil
	}
	ids := map[string][]string{}
	seen := map[historyRef]bool{}
	for _, ref := range refs {
		if (ref.Kind == "endpoint" || ref.Kind == "topic") && endpointUUID.MatchString(ref.ID) && !seen[ref] {
			ids[ref.Kind] = append(ids[ref.Kind], ref.ID)
			seen[ref] = true
		}
	}
	states := make(map[historyRef]historyState)
	for kind, ids := range ids {
		path := inWorkspace("/api/"+kind+"s/history", workspaceID)
		for start := 0; start < len(ids); start += 200 {
			var matches []historyState
			if err := request(ctx, client, http.MethodPost, path, ids[start:min(start+200, len(ids))], &matches); err != nil {
				break
			}
			for _, match := range matches {
				// Match only the requested references; UUID casing is not identity.
				for _, id := range ids[start:min(start+200, len(ids))] {
					if strings.EqualFold(id, match.ID) {
						states[historyRef{Kind: kind, ID: id}] = match
					}
				}
			}
		}
	}
	return states
}

// Shared logs expose aliases, never delivery addresses even if a reference
// resolver returned one. Redaction must precede current-name preference.
func logHistoryName(id string, state historyState) string {
	if strings.Contains(state.Name, "@") || strings.Contains(state.Name, "://") {
		state.Name = ""
	}
	return historyLabel(id, state)
}
