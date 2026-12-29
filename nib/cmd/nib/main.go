// Command nib runs the standalone nib work-plane server and worker.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	return runMainWithSignals(args, stdout, stderr, sigCh)
}

func runMainWithSignals(args []string, stdout, stderr io.Writer, sigCh <-chan os.Signal) int {
	gracefulCtx, forceCtx, stop := signalContexts(context.Background(), sigCh)
	defer stop()
	root := newRootCommand()
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	if err := root.ExecuteContext(withForceContext(gracefulCtx, forceCtx)); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "nib",
		Short:         "Standalone nib work-plane server and worker",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newServerCommand(), newWorkerCommand(), newWaitCommand(), newHarnessCommand())
	return root
}
