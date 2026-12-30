package main

import (
	"context"
	"net/http"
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
	if name == "" {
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

func messageHistoryStates(ctx context.Context, client profile, rows []historyRow) map[string]map[historyRef]historyState {
	byWorkspace := make(map[string][]historyRef)
	for _, row := range rows {
		refs := append(byWorkspace[row.workspaceID], historyRef{Kind: "endpoint", ID: row.fromID})
		if row.sent != nil {
			refs = append(refs, sentHistoryRefs(row.sent)...)
		} else {
			refs = append(refs, historyRef{Kind: "endpoint", ID: row.toID})
			for _, topic := range row.topics {
				refs = append(refs, historyRef{Kind: "topic", ID: topic.ID})
			}
		}
		byWorkspace[row.workspaceID] = refs
	}
	states := make(map[string]map[historyRef]historyState, len(byWorkspace))
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for workspaceID, refs := range byWorkspace {
		states[workspaceID] = fetchHistoryStates(ctx, client, workspaceID, refs)
	}
	return states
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
			for _, ref := range matches {
				states[historyRef{Kind: kind, ID: ref.ID}] = ref
			}
		}
	}
	return states
}
