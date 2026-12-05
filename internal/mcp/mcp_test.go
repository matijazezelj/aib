package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matijazezelj/aib/internal/graph"
	"github.com/matijazezelj/aib/pkg/models"
)

// seedDB writes a small graph to a file database and closes it, the way a scan leaves it.
func seedDB(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "aib.db")
	store, err := graph.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	soon := now.Add(5 * 24 * time.Hour)
	node := func(id string, typ models.AssetType) models.Node {
		return models.Node{ID: id, Name: id, Type: typ, Source: "terraform", Provider: "google",
			Metadata: map[string]string{"zone": "a"}, LastSeen: now, FirstSeen: now}
	}
	nodes := []models.Node{
		node("vpc", models.AssetNetwork), node("vm1", models.AssetVM), node("vm2", models.AssetVM),
		node("vm3", models.AssetVM), node("a", models.AssetVM), node("b", models.AssetVM), node("lonely", models.AssetBucket),
	}
	cert := node("cert", models.AssetCertificate)
	cert.ExpiresAt = &soon
	nodes = append(nodes, cert)
	edge := func(from, to string) models.Edge {
		return models.Edge{ID: graph.GenerateEdgeID(from, to, models.EdgeDependsOn), FromID: from, ToID: to, Type: models.EdgeDependsOn, Metadata: map[string]string{}}
	}
	edges := []models.Edge{edge("vm1", "vpc"), edge("vm2", "vpc"), edge("vm3", "vpc"), edge("a", "b"), edge("b", "a"), edge("vm1", "cert")}
	if err := store.UpsertBatch(ctx, nodes, edges); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordScan(ctx, graph.Scan{Source: "terraform", SourcePath: "x", StartedAt: now, Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestMCP(t *testing.T, path string) *Server {
	t.Helper()
	open := func(ctx context.Context) (Store, graph.GraphEngine, func(), error) {
		s, err := graph.OpenSQLiteStoreReadOnly(ctx, path)
		if err != nil {
			return nil, nil, nil, err
		}
		return s, graph.NewLocalEngine(s), func() { _ = s.Close() }, nil
	}
	return NewServer("aib", "test", ToolsPerCall(open))
}

type rpcResp struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

func roundTrip(t *testing.T, s *Server, reqs ...string) []rpcResp {
	t.Helper()
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var resps []rpcResp
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r rpcResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("bad line %q: %v", line, err)
		}
		resps = append(resps, r)
	}
	return resps
}

func callTool(t *testing.T, s *Server, name, args string) (map[string]any, bool) {
	t.Helper()
	resps := roundTrip(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	var res struct {
		Content []struct{ Type, Text string }
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Content) != 1 || res.Content[0].Type != "text" {
		t.Fatalf("%s: want one text part, got %+v", name, res.Content)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &v); err != nil {
		if res.IsError {
			return map[string]any{"error": res.Content[0].Text}, true
		}
		t.Fatalf("%s: text is not a JSON object: %v\n%s", name, err, res.Content[0].Text)
	}
	return v, res.IsError
}

func TestHandshakeAndList(t *testing.T) {
	s := newTestMCP(t, seedDB(t))
	resps := roundTrip(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`,
	)
	if len(resps) != 3 {
		t.Fatalf("want 3 responses (notification gets none), got %d", len(resps))
	}
	var init struct {
		ServerInfo struct{ Name string } `json:"serverInfo"`
	}
	_ = json.Unmarshal(resps[0].Result, &init)
	if init.ServerInfo.Name != "aib" {
		t.Errorf("serverInfo.name = %q", init.ServerInfo.Name)
	}
	var list struct {
		Tools []struct {
			Name        string
			Annotations map[string]bool
		}
	}
	_ = json.Unmarshal(resps[1].Result, &list)
	if len(list.Tools) != 11 {
		t.Errorf("want 11 tools, got %d", len(list.Tools))
	}
	for _, tl := range list.Tools {
		if !tl.Annotations["readOnlyHint"] || strings.HasPrefix(tl.Name, "aib_") {
			t.Errorf("tool %q: readOnlyHint=%v", tl.Name, tl.Annotations["readOnlyHint"])
		}
	}
	if resps[2].Error == nil || resps[2].Error.Code != -32601 {
		t.Errorf("unknown method: %+v", resps[2].Error)
	}
}

func TestEveryTool(t *testing.T) {
	s := newTestMCP(t, seedDB(t))
	cases := []struct {
		name, args string
		check      func(map[string]any) bool
	}{
		{"stats", `{}`, func(v map[string]any) bool { return v["nodes_total"] == 8.0 }},
		{"nodes", `{"type":"vm","limit":2}`, func(v map[string]any) bool { return v["total"] == 5.0 && v["truncated"] == true }},
		{"node", `{"node_id":"vm1"}`, func(v map[string]any) bool { return len(v["edges_out"].([]any)) == 2 }},
		{"neighbors", `{"node_id":"vpc"}`, func(v map[string]any) bool { return v["total"] == 3.0 }},
		{"impact", `{"node_id":"vpc"}`, func(v map[string]any) bool { return v["affected_total"] == 3.0 }},
		{"audit", `{"severity":"critical"}`, func(v map[string]any) bool { _, ok := v["matched"]; return ok }},
		{"spof", `{}`, func(v map[string]any) bool { return v["total"].(float64) >= 1 }},
		{"cycles", `{}`, func(v map[string]any) bool { return v["total"].(float64) >= 1 }},
		{"orphans", `{}`, func(v map[string]any) bool { return v["total"] == 1.0 }},
		{"certs_expiring", `{"days":30}`, func(v map[string]any) bool { return v["total"] == 1.0 }},
		{"drift", `{}`, func(v map[string]any) bool { return len(v["scans"].([]any)) == 1 }},
		{"drift", `{"scan_id":999}`, func(v map[string]any) bool { return v["drift"].(map[string]any)["available"] == false }},
	}
	for _, c := range cases {
		v, isErr := callTool(t, s, c.name, c.args)
		if isErr || !c.check(v) {
			t.Errorf("%s %s: isError=%v result=%v", c.name, c.args, isErr, v)
		}
	}
	if _, isErr := callTool(t, s, "node", `{"node_id":"missing"}`); !isErr {
		t.Error("unknown node id should be a tool error")
	}
	if _, isErr := callTool(t, s, "nodes", `{"bogus":1}`); isErr {
		t.Error("unknown argument keys are ignored by the decoder")
	}
}

func TestStatsKeysOrderedCountsFirst(t *testing.T) {
	s := newTestMCP(t, seedDB(t))
	resps := roundTrip(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nodes","arguments":{}}}`)
	var res struct{ Content []struct{ Text string } }
	_ = json.Unmarshal(resps[0].Result, &res)
	txt := res.Content[0].Text
	if strings.Index(txt, `"total"`) > strings.Index(txt, `"nodes"`) {
		t.Errorf("counts should come before rows:\n%s", txt[:200])
	}
}

func TestOversizeResultStaysValidJSON(t *testing.T) {
	s := newTestMCP(t, seedDB(t))
	s.maxOutput = 100
	v, isErr := callTool(t, s, "stats", `{}`)
	if !isErr || v["truncated"] != true {
		t.Errorf("want a JSON truncation error, got isError=%v %v", isErr, v)
	}
}

func TestHTTPHandler(t *testing.T) {
	h := newTestMCP(t, seedDB(t)).HTTPHandler("tok")
	do := func(method, body, auth, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if c := do("POST", ping, "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := do("POST", ping, "wrong", "").Code; c != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", c)
	}
	if c := do("POST", ping, "tok", "https://evil.example").Code; c != http.StatusForbidden {
		t.Errorf("foreign origin: %d", c)
	}
	if c := do("POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "tok", "").Code; c != http.StatusAccepted {
		t.Errorf("notification: %d", c)
	}
	if c := do("GET", "", "tok", "").Code; c != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", c)
	}
	w := do("POST", ping, "tok", "http://localhost:3000")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || !strings.Contains(w.Body.String(), `"result":{}`) {
		t.Errorf("ping: %d %s %s", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
}

func TestReadOnlyOpenNeverWrites(t *testing.T) {
	path := seedDB(t)
	ctx := context.Background()
	s, err := graph.OpenSQLiteStoreReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close() //nolint:errcheck // test
	if err := s.UpsertNode(ctx, models.Node{ID: "x", Type: models.AssetVM, Metadata: map[string]string{}}); err == nil {
		t.Error("write on a read-only store should fail")
	}
	if _, err := graph.OpenSQLiteStoreReadOnly(ctx, filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Error("missing database should be an error, not created")
	}
}
