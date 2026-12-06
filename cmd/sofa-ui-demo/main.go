package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lonegunmanb/sofa/internal/uidemo"
)

func parseOptions(args []string) (uidemo.Options, error) {
	fs := flag.NewFlagSet("sofa-ui-demo", flag.ContinueOnError)
	var opts uidemo.Options
	fs.StringVar(&opts.Addr, "addr", "127.0.0.1:8080", "HTTP/WebSocket listen address")
	fs.StringVar(&opts.UIDir, "ui-dir", "", "Optional local built SPA directory (e.g. web/dist); defaults to embedded webui")
	fs.BoolVar(&opts.LiveLogs, "live-logs", true, "Stream periodic mock log lines over WebSocket for RUNNING nodes")
	fs.DurationVar(&opts.LogInterval, "log-interval", 1500*time.Millisecond, "Interval between mock WebSocket log frames")
	if err := fs.Parse(args); err != nil {
		return uidemo.Options{}, err
	}
	return opts, nil
}

func run(ctx context.Context, args []string, out io.Writer) error {
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	ds, err := uidemo.NewServer(opts)
	if err != nil {
		return err
	}
	if err := ds.Start(ctx); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "sofa UI demo server listening on http://%s\n", ds.Addr())
	_, _ = fmt.Fprintf(out, "Preset runs:\n")
	_, _ = fmt.Fprintf(out, "  - http://%s/runs/%s (interactive: .sofaplan vars/HCL, 770+ logs, board, widget decision)\n", ds.Addr(), uidemo.RunIDInteractive)
	_, _ = fmt.Fprintf(out, "  - http://%s/runs/%s (complex: all node kinds/statuses, modules, serialized slices, traps)\n", ds.Addr(), uidemo.RunIDComplex)
	_, _ = fmt.Fprintf(out, "  - http://%s/runs/%s (scale: 36+ nodes, 2x compound folding groups + anomalies)\n", ds.Addr(), uidemo.RunIDScale)
	_, _ = fmt.Fprintf(out, "  - http://%s/runs/%s (diverged: lineage, reused_from & overridden badges)\n", ds.Addr(), uidemo.RunIDDiverged)

	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return ds.Stop(stopCtx)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "sofa-ui-demo: %v\n", err)
		os.Exit(1)
	}
}
