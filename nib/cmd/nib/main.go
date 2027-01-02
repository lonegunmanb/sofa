// Command nib runs the standalone nib work-plane server and worker.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

type usageError struct {
	err error
}

func (e *usageError) Error() string { return e.err.Error() }

func (e *usageError) Unwrap() error { return e.err }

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
		return exitCodeForError(err)
	}
	return 0
}

func exitCodeForError(err error) int {
	var usage *usageError
	if errors.As(err, &usage) {
		return 2
	}
	return 1
}

func usageArgs(validate cobra.PositionalArgs) cobra.PositionalArgs {
	return func(command *cobra.Command, args []string) error {
		if err := validate(command, args); err != nil {
			return &usageError{err: err}
		}
		return nil
	}
}

func unknownCommandUsage(command *cobra.Command, args []string) error {
	if len(args) > 0 {
		return &usageError{err: fmt.Errorf(
			"unknown command for %q; run %q for available commands",
			command.CommandPath(),
			command.CommandPath()+" --help",
		)}
	}
	return nil
}

func showCommandGroupHelp(command *cobra.Command, _ []string) error {
	return command.Help()
}

func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "nib",
		Short:         "Standalone nib work-plane server and worker",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          unknownCommandUsage,
		RunE:          showCommandGroupHelp,
	}
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &usageError{err: err}
	})
	root.AddCommand(
		newServerCommand(),
		newWorkerCommand(),
		newWaitCommand(),
		newHarnessCommand(),
		newDBCommand(),
	)
	return root
}
