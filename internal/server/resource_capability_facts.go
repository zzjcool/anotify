package server

import (
	"context"
	"strconv"
	"strings"

	"github.com/zzjcool/anotify/internal/store"
)

type capabilityFacts struct {
	d    *serverDeps
	nsID string

	switches    map[string]*store.CapabilitySwitch
	switchesErr error

	eligible    map[string]store.NodeEligibility
	eligibleErr error

	deployed       map[string][]*store.Deployment
	candidates     []capabilityDeployCandidate
	candidatesExcl []capabilityDeployExcluded

	resolved    map[string]*store.CapabilityVersion
	resolvedErr error

	observed    map[string]store.CapabilityObserved
	observedErr error

	nodeNames map[string]string

	nsDisplay string
}

func capabilityVersionKey(name string, version int) string {
	return name + "@" + strconv.Itoa(version)
}

func (a *capabilityAPI) pageFacts(ctx context.Context, nsID string, rows []*store.CapabilityVersion) (*capabilityFacts, error) {
	names := make([]string, 0, len(rows))
	refs := make([]string, 0, len(rows))
	queries := make([]store.EligibilityQuery, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		names = append(names, row.Name)
		refs = append(refs, row.Spec.Next...)
		if strings.TrimSpace(row.Digest) == "" {
			continue
		}
		queries = append(queries, store.EligibilityQuery{
			Name: row.Name, Version: row.Version, Spec: row.Spec, Digest: row.Digest,
		})
	}
	if len(names) == 0 {
		return &capabilityFacts{
			d: a.d, nsID: nsID,
			switches:       map[string]*store.CapabilitySwitch{},
			eligible:       map[string]store.NodeEligibility{},
			deployed:       map[string][]*store.Deployment{},
			candidates:     []capabilityDeployCandidate{},
			candidatesExcl: []capabilityDeployExcluded{},
			resolved:       map[string]*store.CapabilityVersion{},
			observed:       map[string]store.CapabilityObserved{},
			nodeNames:      map[string]string{},
		}, nil
	}

	f := &capabilityFacts{d: a.d, nsID: nsID, nsDisplay: a.d.namespaceDisplay(ctx, nsID)}

	f.switches, f.switchesErr = a.d.DB.CapabilitySwitches(ctx, nsID)
	f.observed, f.observedErr = a.d.DB.ObservedForCapabilities(ctx, nsID, names)
	f.resolved, f.resolvedErr = a.d.DB.ResolveRefs(ctx, nsID, refs)
	if len(queries) > 0 {
		results, err := a.d.DB.EligibleNodesBatch(ctx, nsID, queries)
		if err != nil {
			f.eligibleErr = err
		} else {
			f.eligible = make(map[string]store.NodeEligibility, len(results))
			for i, q := range queries {
				f.eligible[capabilityVersionKey(q.Name, q.Version)] = results[i]
			}
		}
	}

	deployed, err := a.d.DB.ListDeploymentsByCapabilityNames(ctx, nsID, names)
	if err != nil {
		return nil, err
	}
	f.deployed = deployed
	if f.nodeNames, err = a.d.DB.NodeNames(ctx); err != nil {
		a.d.logger().Warn("capability status: node names degraded to ids",
			"event", "api.capabilities.status.node_names_failed",
			"namespace_id", nsID, "error", err.Error())
		f.nodeNames = map[string]string{}
	}
	nameOf := func(nodeID string) string {
		if name, ok := f.nodeNames[nodeID]; ok {
			return name
		}
		return nodeID
	}
	if f.candidates, f.candidatesExcl, err = a.deployCandidateStates(ctx, nsID, nameOf); err != nil {
		return nil, err
	}
	return f, nil
}

func (a *capabilityAPI) singleRowFacts(nsID string) *capabilityFacts {
	return &capabilityFacts{d: a.d, nsID: nsID}
}

func (f *capabilityFacts) namespaceName(ctx context.Context, nsID string) string {
	if f.nsDisplay != "" && nsID == f.nsID {
		return f.nsDisplay
	}
	return f.d.namespaceDisplay(ctx, nsID)
}

func (f *capabilityFacts) enabledFor(ctx context.Context, row *store.CapabilityVersion) (bool, error) {
	if f.switchesErr != nil {
		return true, f.switchesErr
	}
	if f.switches != nil {
		if sw := f.switches[row.Name]; sw != nil {
			return sw.Enabled, nil
		}
		return true, nil
	}
	sw, err := f.d.DB.GetCapabilitySwitch(ctx, row.NamespaceID, row.Name)
	if err != nil {
		return true, err
	}
	if sw == nil {
		return true, nil
	}
	return sw.Enabled, nil
}

func (f *capabilityFacts) eligibilityFor(ctx context.Context, row *store.CapabilityVersion) (store.NodeEligibility, error) {
	if f.eligibleErr != nil {
		return store.NodeEligibility{}, f.eligibleErr
	}
	if f.eligible != nil {
		return f.eligible[capabilityVersionKey(row.Name, row.Version)], nil
	}
	eligible, reasons, err := f.d.DB.EligibleNodes(ctx, row.NamespaceID, row.Spec, row.Digest)
	if err != nil {
		return store.NodeEligibility{}, err
	}
	return store.NodeEligibility{Eligible: eligible, Reasons: reasons}, nil
}

func (f *capabilityFacts) deploymentsFor(ctx context.Context, row *store.CapabilityVersion) ([]*store.Deployment, error) {
	if f.deployed != nil {
		return f.deployed[row.Name], nil
	}
	return f.d.DB.ListDeploymentsByCapabilityName(ctx, row.NamespaceID, row.Name)
}

func (f *capabilityFacts) resolveFor(ctx context.Context, row *store.CapabilityVersion, ref string) (*store.CapabilityVersion, error) {
	if f.resolvedErr != nil {
		return nil, f.resolvedErr
	}
	if f.resolved != nil {
		if hit := f.resolved[ref]; hit != nil {
			return hit, nil
		}
		return nil, store.ErrNotFound
	}
	return f.d.DB.ResolveRef(ctx, row.NamespaceID, ref)
}

func (f *capabilityFacts) observedFor(ctx context.Context, row *store.CapabilityVersion) (store.CapabilityObserved, error) {
	if f.observedErr != nil {
		return store.CapabilityObserved{}, f.observedErr
	}
	if f.observed != nil {
		return f.observed[row.Name], nil
	}
	return f.d.DB.ObservedForCapability(ctx, row.NamespaceID, row.Name)
}

func (f *capabilityFacts) candidatesFor(ctx context.Context) ([]capabilityDeployCandidate, []capabilityDeployExcluded, error) {
	if f.candidates != nil {
		return f.candidates, f.candidatesExcl, nil
	}
	return (&capabilityAPI{d: f.d}).deployCandidateStates(ctx, f.nsID, func(nodeID string) string {
		return f.nodeNameFor(ctx, nodeID)
	})
}

func (f *capabilityFacts) nodeNameFor(ctx context.Context, nodeID string) string {
	if nodeID == "" {
		return ""
	}
	if f.nodeNames != nil {
		if name, ok := f.nodeNames[nodeID]; ok {
			return name
		}
		return nodeID
	}
	node, err := f.d.DB.GetNode(ctx, nodeID)
	if err != nil || node == nil {
		return nodeID
	}
	return node.Name
}
