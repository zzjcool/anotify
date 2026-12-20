package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

const (
	kindCapabilityPlacement = "CapabilityPlacement"

	reasonPlacementAuto   = "placement_auto"
	reasonPlacementManual = "placement_manual"
)

type capabilityPlacementSpecDoc struct {
	Mode      string   `json:"mode"`
	MatchTags []string `json:"matchTags"`
}

type capabilityPlacementNodeDoc struct {
	Name   string   `json:"name"`
	Online bool     `json:"online"`
	Tags   []string `json:"tags"`
	State  string   `json:"state"`
}

type capabilityPlacementExcludedDoc struct {
	Name        string   `json:"name"`
	Reason      string   `json:"reason"`
	MissingTags []string `json:"missingTags"`
}

type capabilityPlacementStatusDoc struct {
	MatchedNodes  []capabilityPlacementNodeDoc     `json:"matchedNodes"`
	ExcludedNodes []capabilityPlacementExcludedDoc `json:"excludedNodes"`
}

func (a *capabilityAPI) placementGet(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r); err != nil {
		writeAPIError(w, err)
		return
	}
	name, err := capabilityNameOrBadRequest(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	placement, err := a.d.DB.GetCapabilityPlacement(r.Context(), ns, name)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	env, err := a.placementEnvelope(r.Context(), ns, name, placement)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

func (a *capabilityAPI) placementPut(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r); err != nil {
		writeAPIError(w, err)
		return
	}
	name, err := capabilityNameOrBadRequest(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var spec capabilityPlacementSpecDoc
	meta, err := decodeWriteEnvelope(r, kindCapabilityPlacement, &spec)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := checkMetaNamespace(meta, r.PathValue("ns")); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectMetaNameChange(meta, name); err != nil {
		writeAPIError(w, err)
		return
	}
	actor := auth.UserIDFromContext(r.Context())
	placement, err := a.d.DB.PutCapabilityPlacement(r.Context(), ns, name, store.CapabilityPlacementSpec{
		Mode:      spec.Mode,
		MatchTags: spec.MatchTags,
	}, strings.TrimSpace(meta.ResourceVersion), actor)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	syncPlacementAfterWrite(a.d, r.Context(), ns, name, "placement_put")
	a.d.logger().Info("capability placement updated",
		"event", "capability.placement.updated",
		"namespace", a.d.namespaceDisplay(r.Context(), ns),
		"capability", name,
		"actor", actor,
		"mode", placement.Mode,
		"match_tags", placement.MatchTags,
	)
	env, err := a.placementEnvelope(r.Context(), ns, name, placement)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

func (a *capabilityAPI) placementSync(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r); err != nil {
		writeAPIError(w, err)
		return
	}
	name, err := capabilityNameOrBadRequest(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := nodeRejectNonEmptyBody(r, "placement sync"); err != nil {
		writeAPIError(w, err)
		return
	}
	placement, err := a.d.DB.GetCapabilityPlacement(r.Context(), ns, name)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if placement.Mode != store.PlacementModeAuto {
		writeAPIError(w, errStatus(http.StatusConflict, reasonPlacementManual,
			"该能力为手动放置模式：请改用 deploy 端点或先将放置规则切为 auto"))
		return
	}
	if a.d.Hub == nil {
		writeAPIError(w, errStatus(http.StatusInternalServerError, reasonInternal,
			"node transport is not wired: cannot sync placement"))
		return
	}
	if err := a.d.Hub.RetryPlacementSync(r.Context(), ns, name, "explicit_sync"); err != nil {
		writeAPIError(w, err)
		return
	}
	fresh, err := a.d.DB.GetCapabilityPlacement(r.Context(), ns, name)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	env, err := a.placementEnvelope(r.Context(), ns, name, fresh)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

func (a *capabilityAPI) placementEnvelope(ctx context.Context, nsID, name string, placement *store.CapabilityPlacement) (apiEnvelope, error) {
	spec := capabilityPlacementSpecDoc{Mode: store.PlacementModeManual, MatchTags: []string{}}
	if placement != nil {
		if strings.TrimSpace(placement.Mode) != "" {
			spec.Mode = placement.Mode
		}
		if placement.MatchTags != nil {
			spec.MatchTags = append([]string{}, placement.MatchTags...)
		}
	}
	status, err := a.placementStatus(ctx, nsID, name, spec)
	if err != nil {
		return apiEnvelope{}, err
	}
	meta := objectMeta{Name: name, Namespace: a.d.namespaceDisplay(ctx, nsID)}
	if placement != nil && placement.ID != "" && placement.ResourceVersion > 0 {
		meta.ResourceVersion = store.ResourceVersion(placement.ID, placement.ResourceVersion)
	}
	return newEnvelope(kindCapabilityPlacement, meta, spec, status), nil
}

func (a *capabilityAPI) placementStatus(ctx context.Context, nsID, capName string, spec capabilityPlacementSpecDoc) (capabilityPlacementStatusDoc, error) {
	status := capabilityPlacementStatusDoc{
		MatchedNodes:  []capabilityPlacementNodeDoc{},
		ExcludedNodes: []capabilityPlacementExcludedDoc{},
	}
	st, err := a.d.DB.PlacementStatus(ctx, nsID, capName, store.CapabilityPlacementSpec{
		Mode:      spec.Mode,
		MatchTags: spec.MatchTags,
	})
	if err != nil {
		return status, err
	}
	if st == nil {
		return status, nil
	}
	nodes, err := a.d.DB.ListNodes(ctx)
	if err != nil {
		return status, err
	}
	nodeIDs := make(map[string]string, len(nodes))
	for _, node := range nodes {
		if node != nil {
			nodeIDs[node.Name] = node.ID
		}
	}
	for _, item := range st.MatchedNodes {
		tags := []string{}
		if item.Tags != nil {
			tags = append(tags, item.Tags...)
		}
		online := item.Online
		if a.d.Hub != nil {
			if id, ok := nodeIDs[item.Name]; ok {
				online = a.d.Hub.Online(id)
			}
		}
		state := item.State
		switch state {
		case store.PlacementNodeStateDeployed, store.PlacementNodeStateStale:
		default:
			state = store.PlacementNodeStateMissing
		}
		status.MatchedNodes = append(status.MatchedNodes, capabilityPlacementNodeDoc{
			Name:   item.Name,
			Online: online,
			Tags:   tags,
			State:  state,
		})
	}
	for _, item := range st.ExcludedNodes {
		missing := []string{}
		if item.MissingTags != nil {
			missing = append(missing, item.MissingTags...)
		}
		status.ExcludedNodes = append(status.ExcludedNodes, capabilityPlacementExcludedDoc{
			Name:        item.Name,
			Reason:      item.Reason,
			MissingTags: missing,
		})
	}
	return status, nil
}
