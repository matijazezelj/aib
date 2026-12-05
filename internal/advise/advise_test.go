package advise

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matijazezelj/aib/internal/graph"
	"github.com/matijazezelj/aib/pkg/models"
)

func seeded(t *testing.T) *graph.SQLiteStore {
	t.Helper()
	ctx := context.Background()
	store, err := graph.NewSQLiteStore(filepath.Join(t.TempDir(), "aib.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	soon := now.Add(3 * 24 * time.Hour)
	nodes := []models.Node{
		{ID: "tf:network:vpc", Name: "vpc", Type: models.AssetNetwork, Source: "terraform", Metadata: map[string]string{"password": "hunter2"}, LastSeen: now, FirstSeen: now},
		{ID: "tf:vm:a", Name: "a", Type: models.AssetVM, Source: "terraform", Metadata: map[string]string{}, LastSeen: now, FirstSeen: now},
		{ID: "tf:vm:b", Name: "b", Type: models.AssetVM, Source: "terraform", Metadata: map[string]string{}, LastSeen: now, FirstSeen: now},
		{ID: "tf:vm:c", Name: "c", Type: models.AssetVM, Source: "terraform", Metadata: map[string]string{}, LastSeen: now, FirstSeen: now},
		{ID: "k8s:certificate:tls", Name: "tls", Type: models.AssetCertificate, Source: "kubernetes", Metadata: map[string]string{}, ExpiresAt: &soon, LastSeen: now, FirstSeen: now},
	}
	var edges []models.Edge
	for _, from := range []string{"tf:vm:a", "tf:vm:b", "tf:vm:c"} {
		edges = append(edges, models.Edge{ID: graph.GenerateEdgeID(from, "tf:network:vpc", models.EdgeDependsOn), FromID: from, ToID: "tf:network:vpc", Type: models.EdgeDependsOn, Metadata: map[string]string{}})
	}
	if err := store.UpsertBatch(ctx, nodes, edges); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestSummarizeLeavesOutMetadata(t *testing.T) {
	store := seeded(t)
	s, err := Summarize(context.Background(), store, graph.NewLocalEngine(store), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s.Nodes != 5 || s.Edges != 3 || s.NodesBySource["kubernetes"] != 1 {
		t.Errorf("counts: %+v", s)
	}
	if len(s.SPOFs) != 1 || s.SPOFs[0].ID != "tf:network:vpc" || s.SPOFs[0].Affected != 3 {
		t.Errorf("spofs: %+v", s.SPOFs)
	}
	if len(s.Expiring) != 1 || s.Expiring[0].Days > 3 {
		t.Errorf("expiring: %+v", s.Expiring)
	}
	if s.Orphans != 1 {
		t.Errorf("orphans: %d", s.Orphans)
	}
	msgs, err := Prompt(s, "security")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(msgs[1].Content, "hunter2") || strings.Contains(msgs[1].Content, "password") {
		t.Error("node metadata leaked into the prompt")
	}
	if !strings.Contains(msgs[1].Content, "Focus especially on: security") {
		t.Error("focus missing")
	}
}

func TestGroupFindings(t *testing.T) {
	var fs []graph.Finding
	for i := 0; i < 7; i++ {
		fs = append(fs, graph.Finding{Severity: graph.SeverityWarning, Rule: "w", ResourceID: "r"})
	}
	fs = append(fs, graph.Finding{Severity: graph.SeverityCritical, Rule: "c", ResourceID: "x"})
	g := groupFindings(fs)
	if len(g) != 2 || g[0].Rule != "c" || g[1].Count != 7 || len(g[1].Resources) != maxGroupResources {
		t.Errorf("groups: %+v", g)
	}
}

func TestClientComplete(t *testing.T) {
	var got struct {
		Model    string
		Messages []Message
	}
	var auth, label string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		auth, label = r.Header.Get("Authorization"), r.Header.Get("X-Hib-Client")
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"## Top priorities\n1. fix it"}}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1/", Model: "hib/auto", APIKey: "k"}
	out, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "fix it") || got.Model != "hib/auto" || auth != "Bearer k" || label != "aib" {
		t.Errorf("out=%q model=%q auth=%q label=%q", out, got.Model, auth, label)
	}
}

func TestClientErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{403, `{"error":{"message":"egress refused"}}`, "HTTP 403"},
		{200, `{"error":{"message":"guard said no"}}`, "guard said no"},
		{200, `{"choices":[]}`, "empty reply"},
		{200, `not json`, "unexpected reply"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := (&Client{BaseURL: srv.URL, Model: "m"}).Complete(context.Background(), nil)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%d %s: err=%v, want %q", tc.status, tc.body, err, tc.want)
		}
	}
}

func TestResolveAPIKey(t *testing.T) {
	t.Setenv("AIB_ADVISE_API_KEY", "")
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("filekey\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if k, _ := ResolveAPIKey("", f); k != "filekey" {
		t.Errorf("file: %q", k)
	}
	t.Setenv("AIB_ADVISE_API_KEY", "envkey")
	if k, _ := ResolveAPIKey("", f); k != "envkey" {
		t.Errorf("env: %q", k)
	}
	if k, _ := ResolveAPIKey("flag", f); k != "flag" {
		t.Errorf("explicit: %q", k)
	}
	t.Setenv("AIB_ADVISE_API_KEY", "")
	if k, err := ResolveAPIKey("", filepath.Join(t.TempDir(), "none")); k != "" || err != nil {
		t.Errorf("missing file: %q %v", k, err)
	}
}
