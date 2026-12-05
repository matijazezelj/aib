package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/matijazezelj/aib/internal/config"
	"github.com/matijazezelj/aib/internal/graph"
	"github.com/matijazezelj/aib/internal/mcp"
	"github.com/spf13/cobra"
)

const mcpTokenKey = "AIB_MCP_TOKEN" // #nosec G101 -- name of the variable and file key, not a credential

func defaultMCPTokenFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "aib", "mcp.env")
}

func (a *cliApp) mcpCmd() *cobra.Command {
	var httpAddr, tokenFile string
	var noAuth bool
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve the asset graph to coding agents over MCP (read-only)",
		Long: `Serve a read-only view of the asset graph over the Model Context Protocol.

Without --http it speaks MCP on stdin/stdout, for agents that spawn it
(e.g. claude mcp add aib -- aib mcp --db /path/aib.db).

With --http it serves streamable HTTP at http://<addr>/mcp, for clients such
as hib's trusted read-only MCP servers. Requests need
"Authorization: Bearer <token>"; the token is read from $AIB_MCP_TOKEN or from
the AIB_MCP_TOKEN=... line in --token-file, which is created (mode 0600) with
a random token if it does not exist.

Tools: stats, nodes, node, neighbors, impact, audit, spof, cycles, orphans,
certs_expiring, drift.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Read-only and local: no writes, no migrations, no Memgraph (network).
			// With --db the config file isn't read at all, so it runs in a bare sandbox.
			path := a.dbPath
			if path == "" {
				cfg, err := config.Load(a.cfgFile)
				if err != nil {
					return fmt.Errorf("loading config: %w", err)
				}
				path = cfg.Storage.Path
			}
			// Fail fast on a missing or foreign database, then open per call.
			probe, err := graph.OpenSQLiteStoreReadOnly(cmd.Context(), path)
			if err != nil {
				return err
			}
			_ = probe.Close()
			open := func(ctx context.Context) (mcp.Store, graph.GraphEngine, func(), error) {
				store, err := graph.OpenSQLiteStoreReadOnly(ctx, path)
				if err != nil {
					return nil, nil, nil, err
				}
				return store, graph.NewLocalEngine(store), func() { _ = store.Close() }, nil
			}

			srv := mcp.NewServer("aib", a.version, mcp.ToolsPerCall(open))
			if httpAddr == "" {
				// stdio: the client ends us by closing stdin (or with a signal's default action).
				return srv.Serve(cmd.Context(), a.in, a.out)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			token := ""
			if !noAuth {
				token, err = loadOrCreateMCPToken(tokenFile)
				if err != nil {
					return err
				}
			}
			if !isLoopback(httpAddr) {
				a.logger.Warn("MCP server listening beyond loopback; the graph is readable by anyone holding the token", "addr", httpAddr)
			}
			if noAuth && !isLoopback(httpAddr) {
				return errors.New("--no-auth is only allowed on a loopback address")
			}

			mux := http.NewServeMux()
			mux.Handle("/mcp", srv.HTTPHandler(token))
			hs := &http.Server{Addr: httpAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
			errc := make(chan error, 1)
			go func() { errc <- hs.ListenAndServe() }()
			a.logger.Info("aib MCP server listening", "url", "http://"+httpAddr+"/mcp", "auth", !noAuth, "token_file", tokenFile)
			select {
			case err := <-errc:
				return err
			case <-ctx.Done():
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return hs.Shutdown(shutCtx)
			}
		},
	}
	cmd.Flags().StringVar(&httpAddr, "http", "", "serve streamable HTTP on this address (e.g. 127.0.0.1:8091) instead of stdio")
	cmd.Flags().StringVar(&tokenFile, "token-file", defaultMCPTokenFile(), "KEY=VALUE file holding "+mcpTokenKey+" (HTTP only)")
	cmd.Flags().BoolVar(&noAuth, "no-auth", false, "HTTP without a bearer token (loopback only)")
	return cmd
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loadOrCreateMCPToken returns $AIB_MCP_TOKEN, else the AIB_MCP_TOKEN line of
// path, creating path with a fresh random token if it does not exist.
func loadOrCreateMCPToken(path string) (string, error) {
	if t := strings.TrimSpace(os.Getenv(mcpTokenKey)); t != "" {
		return t, nil
	}
	if path == "" {
		return "", fmt.Errorf("no token: set %s or --token-file", mcpTokenKey)
	}
	f, err := os.Open(path) // #nosec G304 -- path from the user's --token-file flag
	if err == nil {
		defer f.Close() //nolint:errcheck // read-only
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
			if ok && strings.TrimSpace(k) == mcpTokenKey {
				if t := strings.Trim(strings.TrimSpace(v), `"'`); t != "" {
					return t, nil
				}
			}
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%s has no %s line", path, mcpTokenKey)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	t := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(mcpTokenKey+"="+t+"\n"), 0o600); err != nil {
		return "", err
	}
	return t, nil
}
