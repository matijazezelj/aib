package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/matijazezelj/aib/internal/graph"
	"github.com/matijazezelj/aib/pkg/models"
)

// Store is the slice of the SQLite store the tools read from.
type Store interface {
	graph.Store
	NodeCountByType(ctx context.Context) (map[string]int, error)
	EdgeCountByType(ctx context.Context) (map[string]int, error)
	ExpiringNodes(ctx context.Context, days int) ([]models.Node, error)
}

const defaultLimit = 100

// nodeBrief is a node without its bulky metadata, for list results.
type nodeBrief struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	Source    string     `json:"source"`
	Provider  string     `json:"provider,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func brief(n models.Node) nodeBrief {
	return nodeBrief{ID: n.ID, Name: n.Name, Type: string(n.Type), Source: n.Source, Provider: n.Provider, ExpiresAt: n.ExpiresAt}
}

func briefs(nodes []models.Node, limit int) (out []nodeBrief, truncated bool) {
	out = make([]nodeBrief, 0, min(len(nodes), limit))
	for i, n := range nodes {
		if i >= limit {
			return out, true
		}
		out = append(out, brief(n))
	}
	return out, false
}

func obj(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

func decode(raw json.RawMessage, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func limitOr(n int) int {
	if n <= 0 {
		return defaultLimit
	}
	return min(n, 1000)
}

func mustNode(ctx context.Context, store Store, id string) (*models.Node, error) {
	if id == "" {
		return nil, fmt.Errorf("node_id is required")
	}
	n, err := store.GetNode(ctx, id)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, fmt.Errorf("node %q not found; use the nodes tool to find ids", id)
	}
	return n, nil
}

// Tools returns the read-only AIB tool set.
func Tools(store Store, engine graph.GraphEngine) []Tool {
	return []Tool{
		{
			Name:        "stats",
			Description: "Overview of the infrastructure graph: node and edge counts by type, recent scans, and audit finding counts. Call this first.",
			InputSchema: obj(nil),
			Handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
				nodes, err := store.NodeCountByType(ctx)
				if err != nil {
					return nil, err
				}
				edges, err := store.EdgeCountByType(ctx)
				if err != nil {
					return nil, err
				}
				scans, err := store.ListScans(ctx, 5)
				if err != nil {
					return nil, err
				}
				audit, err := graph.RunAudit(ctx, store)
				if err != nil {
					return nil, err
				}
				return om(
					"nodes_total", sum(nodes), "edges_total", sum(edges), "audit_summary", audit.Summary,
					"nodes_by_type", nodes, "edges_by_type", edges, "recent_scans", scans,
				), nil
			},
		},
		{
			Name:        "nodes",
			Description: "List infrastructure assets (id, name, type, source, provider). Filter by type (e.g. vm, database, bucket, pod, service, secret, certificate; stats lists the types present), source (terraform, kubernetes, ansible, compose, cloudformation, pulumi) or provider.",
			InputSchema: obj(map[string]any{
				"type": str("asset type"), "source": str("IaC source"), "provider": str("cloud provider"),
				"stale_days": num("only nodes not seen in this many days"), "limit": num("max results (default 100)"),
			}),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					Type, Source, Provider string
					StaleDays              int `json:"stale_days"`
					Limit                  int
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				nodes, err := store.ListNodes(ctx, graph.NodeFilter{Type: a.Type, Source: a.Source, Provider: a.Provider, StaleDays: a.StaleDays})
				if err != nil {
					return nil, err
				}
				list, trunc := briefs(nodes, limitOr(a.Limit))
				return om("total", len(nodes), "truncated", trunc, "nodes", list), nil
			},
		},
		{
			Name:        "node",
			Description: "Full detail of one asset: metadata (config attributes from IaC), plus its incoming and outgoing edges.",
			InputSchema: obj(map[string]any{"node_id": str("asset id, as listed by aib_nodes")}, "node_id"),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					NodeID string `json:"node_id"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				n, err := mustNode(ctx, store, a.NodeID)
				if err != nil {
					return nil, err
				}
				out, err := store.GetEdgesFrom(ctx, a.NodeID)
				if err != nil {
					return nil, err
				}
				in, err := store.GetEdgesTo(ctx, a.NodeID)
				if err != nil {
					return nil, err
				}
				return om("node", n, "edges_out", out, "edges_in", in), nil
			},
		},
		{
			Name:        "neighbors",
			Description: "Assets directly connected to one asset, in either direction.",
			InputSchema: obj(map[string]any{"node_id": str("asset id")}, "node_id"),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					NodeID string `json:"node_id"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if _, err := mustNode(ctx, store, a.NodeID); err != nil {
					return nil, err
				}
				nodes, err := engine.Neighbors(ctx, a.NodeID)
				if err != nil {
					return nil, err
				}
				list, trunc := briefs(nodes, 500)
				return om("node_id", a.NodeID, "total", len(nodes), "truncated", trunc, "neighbors", list), nil
			},
		},
		{
			Name:        "impact",
			Description: "Blast radius: every asset that breaks if this one fails or is changed, with the dependency path to each and counts by type.",
			InputSchema: obj(map[string]any{"node_id": str("asset id"), "limit": num("max affected assets listed (default 100)")}, "node_id"),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					NodeID string `json:"node_id"`
					Limit  int
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if _, err := mustNode(ctx, store, a.NodeID); err != nil {
					return nil, err
				}
				res, err := engine.BlastRadius(ctx, a.NodeID)
				if err != nil {
					return nil, err
				}
				type affected struct {
					ID   string   `json:"id"`
					Type string   `json:"type,omitempty"`
					Via  string   `json:"via"`
					Path []string `json:"path"`
				}
				nodes := append([]graph.ImpactNode(nil), res.Nodes...)
				sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Depth < nodes[j].Depth })
				limit := limitOr(a.Limit)
				list := make([]affected, 0, min(len(nodes), limit))
				for i, n := range nodes {
					if i >= limit {
						break
					}
					t := ""
					if n.Node != nil {
						t = string(n.Node.Type)
					}
					list = append(list, affected{ID: n.NodeID, Type: t, Via: string(n.EdgeType), Path: n.PathFromRoot})
				}
				return om(
					"root", a.NodeID, "affected_total", res.AffectedNodes, "truncated", len(nodes) > limit,
					"affected_by_type", res.AffectedByType, "affected", list,
				), nil
			},
		},
		{
			Name:        "audit",
			Description: "Security and reliability findings across the graph (public databases, unencrypted storage, open firewall rules, privileged containers, missing resource limits, mutable image tags, …). Optionally only for one asset or one severity.",
			InputSchema: obj(map[string]any{
				"node_id":  str("only findings for this asset"),
				"severity": map[string]any{"type": "string", "enum": []string{"critical", "warning", "info"}},
				"limit":    num("max findings listed (default 100)"),
			}),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					NodeID   string `json:"node_id"`
					Severity string
					Limit    int
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				rep, err := graph.RunAudit(ctx, store)
				if err != nil {
					return nil, err
				}
				if a.NodeID != "" {
					rep = rep.FilterByNode(a.NodeID)
				}
				findings := rep.Findings[:0:0]
				for _, f := range rep.Findings {
					if a.Severity == "" || string(f.Severity) == a.Severity {
						findings = append(findings, f)
					}
				}
				matched := len(findings)
				limit := limitOr(a.Limit)
				trunc := matched > limit
				if trunc {
					findings = findings[:limit]
				}
				return om("summary", rep.Summary, "matched", matched, "truncated", trunc, "findings", findings), nil
			},
		},
		{
			Name:        "spof",
			Description: "Single points of failure: assets whose failure takes down at least min_affected others, largest first.",
			InputSchema: obj(map[string]any{"min_affected": num("minimum blast radius (default 3)"), "limit": num("max results (default 20)")}),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					MinAffected int `json:"min_affected"`
					Limit       int
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if a.MinAffected <= 0 {
					a.MinAffected = 3
				}
				if a.Limit <= 0 {
					a.Limit = 20
				}
				spofs, err := engine.FindSPOF(ctx, a.MinAffected)
				if err != nil {
					return nil, err
				}
				type row struct {
					nodeBrief
					AffectedCount  int            `json:"affected_count"`
					AffectedByType map[string]int `json:"affected_by_type"`
				}
				rows := make([]row, 0, min(len(spofs), a.Limit))
				for i, s := range spofs {
					if i >= a.Limit || s.Node == nil {
						break
					}
					rows = append(rows, row{brief(*s.Node), s.AffectedCount, s.AffectedByType})
				}
				return om("total", len(spofs), "spofs", rows), nil
			},
		},
		{
			Name:        "cycles",
			Description: "Circular dependencies in the graph (each cycle as a list of asset ids).",
			InputSchema: obj(nil),
			Handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
				c, err := engine.FindCycles(ctx)
				if err != nil {
					return nil, err
				}
				shown := c
				if len(shown) > 50 {
					shown = shown[:50]
				}
				return om("total", len(c), "truncated", len(c) > len(shown), "cycles", shown), nil
			},
		},
		{
			Name:        "orphans",
			Description: "Assets with no connections at all: often leftovers, unused resources or missing wiring.",
			InputSchema: obj(map[string]any{"limit": num("max results (default 100)")}),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct{ Limit int }
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				nodes, err := engine.FindOrphans(ctx)
				if err != nil {
					return nil, err
				}
				list, trunc := briefs(nodes, limitOr(a.Limit))
				return om("total", len(nodes), "truncated", trunc, "orphans", list), nil
			},
		},
		{
			Name:        "certs_expiring",
			Description: "Certificates (and other assets with an expiry) that expire within the given number of days.",
			InputSchema: obj(map[string]any{"days": num("window in days (default 30)")}),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct{ Days int }
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if a.Days <= 0 {
					a.Days = 30
				}
				nodes, err := store.ExpiringNodes(ctx, a.Days)
				if err != nil {
					return nil, err
				}
				list, trunc := briefs(nodes, 500)
				return om("days", a.Days, "total", len(nodes), "truncated", trunc, "expiring", list), nil
			},
		},
		{
			Name:        "drift",
			Description: "What changed in the last scan(s): assets and edges added, removed or modified. Without scan_id, the most recent scans with their drift.",
			InputSchema: obj(map[string]any{"scan_id": num("scan id from stats recent_scans"), "limit": num("scans to include when scan_id is omitted (default 3)")}),
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var a struct {
					ScanID int64 `json:"scan_id"`
					Limit  int
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if a.ScanID > 0 {
					d, err := store.GetDiff(ctx, a.ScanID)
					if err != nil {
						return nil, err
					}
					return om("scan_id", a.ScanID, "drift", driftBrief(d, 100)), nil
				}
				if a.Limit <= 0 {
					a.Limit = 3
				}
				scans, err := store.ListScans(ctx, a.Limit)
				if err != nil {
					return nil, err
				}
				out := make([]ordered, 0, len(scans))
				for _, s := range scans {
					d, err := store.GetDiff(ctx, s.ID)
					if err != nil {
						return nil, err
					}
					out = append(out, om("scan", s, "drift", driftBrief(d, 25)))
				}
				return om("scans", out), nil
			},
		},
	}
}

func sum(m map[string]int) int {
	t := 0
	for _, v := range m {
		t += v
	}
	return t
}

// ordered is a JSON object that keeps its keys in the order given, so counts and
// truncation flags come before the rows they describe.
type ordered []any

func om(kv ...any) ordered { return ordered(kv) }

func (o ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i := 0; i+1 < len(o); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(fmt.Sprint(o[i]))
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(o[i+1])
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func capped[T any](xs []T, n int) []T {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}

// driftBrief gives a scan's drift as counts first, then at most n of each change.
func driftBrief(d *graph.DriftSummary, n int) any {
	if d == nil {
		return om("available", false)
	}
	return om(
		"is_initial", d.IsInitial,
		"counts", om("nodes_added", len(d.NodesAdded), "nodes_removed", len(d.NodesRemoved), "nodes_modified", len(d.NodesModified),
			"edges_added", len(d.EdgesAdded), "edges_removed", len(d.EdgesRemoved)),
		"limit_per_list", n,
		"nodes_added", capped(d.NodesAdded, n), "nodes_removed", capped(d.NodesRemoved, n),
		"nodes_modified", capped(d.NodesModified, n),
		"edges_added", capped(d.EdgesAdded, n), "edges_removed", capped(d.EdgesRemoved, n),
	)
}

// Opener opens the store for one tool call; release closes it.
type Opener func(ctx context.Context) (store Store, engine graph.GraphEngine, release func(), err error)

// ToolsPerCall is Tools with the store opened afresh for every call, so a
// long-lived server always reads the latest scan and holds no file open between calls.
func ToolsPerCall(open Opener) []Tool {
	defs := Tools(nil, nil) // handlers only touch store/engine when called
	for i := range defs {
		name := defs[i].Name
		defs[i].Handler = func(ctx context.Context, args json.RawMessage) (any, error) {
			store, engine, release, err := open(ctx)
			if err != nil {
				return nil, err
			}
			defer release()
			for _, t := range Tools(store, engine) {
				if t.Name == name {
					return t.Handler(ctx, args)
				}
			}
			return nil, fmt.Errorf("unknown tool %q", name)
		}
	}
	return defs
}
