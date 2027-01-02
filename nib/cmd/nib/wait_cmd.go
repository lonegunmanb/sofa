package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lonegunmanb/sofa/nib/client"
)

const defaultNibEndpoint = "http://127.0.0.1:8080"

type waitConfig struct {
	server     string
	token      string
	generation uint64
	timeout    time.Duration
}

func newWaitCommand() *cobra.Command {
	cfg := waitConfig{}
	cmd := &cobra.Command{
		Use:   "wait <task_id>",
		Short: "Wait for the server-confirmed terminal receipt of a task",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWaitCommand(cmd, args[0], cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.server, "server", envDefault("NIB_ENDPOINT"), "nib server base URL (env: NIB_ENDPOINT)")
	cmd.Flags().StringVar(&cfg.token, "token", envDefault("NIB_API_TOKEN"), "API bearer token (env: NIB_API_TOKEN)")
	cmd.Flags().Uint64Var(&cfg.generation, "generation", 0, "expected task generation (0 matches any)")
	cmd.Flags().DurationVar(&cfg.timeout, "timeout", 0, "maximum wait duration (0 waits until cancelled)")
	return cmd
}

func runWaitCommand(cmd *cobra.Command, taskID string, cfg waitConfig) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return errors.New("nib wait: task_id is required")
	}
	ctx := context.Background()
	if cmd != nil && cmd.Context() != nil {
		ctx = cmd.Context()
	}
	if cfg.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.timeout)
		defer cancel()
	}
	endpoint := strings.TrimSpace(cfg.server)
	if endpoint == "" {
		endpoint = defaultNibEndpoint
	}
	resp, err := client.New(endpoint, strings.TrimSpace(cfg.token)).
		WaitTask(ctx, taskID, cfg.generation)
	if err != nil {
		return fmt.Errorf("nib wait: %w", err)
	}
	if resp == nil || resp.Terminal == nil {
		return errors.New("nib wait: server did not return a terminal receipt")
	}
	encoded, err := json.MarshalIndent(resp.Terminal, "", "  ")
	if err != nil {
		return fmt.Errorf("nib wait: encode terminal receipt: %w", err)
	}
	if cmd == nil || cmd.OutOrStdout() == nil {
		return nil
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
	if err != nil {
		return fmt.Errorf("nib wait: write terminal receipt: %w", err)
	}
	return nil
}
