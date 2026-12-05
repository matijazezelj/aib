package main

import (
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/matijazezelj/aib/internal/advise"
	"github.com/matijazezelj/aib/internal/config"
	"github.com/matijazezelj/aib/internal/graph"
	"github.com/spf13/cobra"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func (a *cliApp) adviseCmd() *cobra.Command {
	var baseURL, model, keyFile, focus string
	var dryRun bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "advise",
		Short: "Ask a model for recommendations about the scanned infrastructure",
		Long: `Summarise the asset graph and ask a language model what to fix first.

The summary holds counts, asset ids and types, audit findings grouped by rule,
single points of failure, cycles, orphans, expiring certificates and the last
scan's drift. Node metadata (IaC attributes) is never sent. Use --dry-run to see
exactly what would be sent.

It talks to any OpenAI-compatible /chat/completions endpoint. By default that
is hib's local router (http://127.0.0.1:4141/v1, model hib/auto, key from
~/.hib/token), which redacts secrets and logs what leaves the machine.
Override with --base-url/--model/--key-file or AIB_ADVISE_BASE_URL,
AIB_ADVISE_MODEL and AIB_ADVISE_API_KEY.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := a.dbPath
			if path == "" {
				cfg, err := config.Load(a.cfgFile)
				if err != nil {
					return fmt.Errorf("loading config: %w", err)
				}
				path = cfg.Storage.Path
			}
			ctx := cmd.Context()
			store, err := graph.OpenSQLiteStoreReadOnly(ctx, path)
			if err != nil {
				return err
			}
			defer store.Close() //nolint:errcheck // best-effort cleanup

			summary, err := advise.Summarize(ctx, store, graph.NewLocalEngine(store), time.Now())
			if err != nil {
				return err
			}
			if summary.Nodes == 0 {
				return fmt.Errorf("the graph is empty: scan something first")
			}
			msgs, err := advise.Prompt(summary, focus)
			if err != nil {
				return err
			}
			if dryRun {
				if a.jsonOutput() {
					return a.writeJSON(map[string]any{"base_url": baseURL, "model": model, "messages": msgs})
				}
				_, _ = fmt.Fprintf(a.out, "Would send to %s (model %s):\n\n", baseURL, model)
				for _, m := range msgs {
					_, _ = fmt.Fprintf(a.out, "--- %s ---\n%s\n\n", m.Role, m.Content)
				}
				return nil
			}

			key, err := advise.ResolveAPIKey("", keyFile)
			if err != nil {
				return err
			}
			client := &advise.Client{BaseURL: baseURL, Model: model, APIKey: key}
			if timeout > 0 {
				client.HTTP = newHTTPClient(timeout)
			}
			a.logger.Info("asking for recommendations", "endpoint", baseURL, "model", model)
			reply, err := client.Complete(ctx, msgs)
			if err != nil {
				return err
			}
			if a.jsonOutput() {
				return a.writeJSON(map[string]any{"model": model, "summary": summary, "recommendations": reply})
			}
			_, _ = fmt.Fprintln(a.out, reply)
			return nil
		},
	}
	cmd.Flags().StringVar(&baseURL, "base-url", envOr("AIB_ADVISE_BASE_URL", advise.DefaultBaseURL), "OpenAI-compatible API base URL")
	cmd.Flags().StringVar(&model, "model", envOr("AIB_ADVISE_MODEL", advise.DefaultModel), "model name")
	cmd.Flags().StringVar(&keyFile, "key-file", "", "file whose first line is the API key (default ~/.hib/token)")
	cmd.Flags().StringVar(&focus, "focus", "", "what to focus on, e.g. \"security\" or \"the payments namespace\"")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print what would be sent and stop")
	cmd.Flags().DurationVar(&timeout, "timeout", advise.DefaultTimeout, "how long to wait for the answer")
	return cmd
}

func newHTTPClient(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
