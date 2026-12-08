package bridge

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// Mode identifies which helper process the plugin binary should run as.
type Mode string

const (
	// ModeServer is the go-plugin gRPC harness server.
	ModeServer Mode = "server"
	// ModeMCP is the MCP stdio bridge.
	ModeMCP Mode = "mcp-stdio-bridge"
	// ModeHook is the PreToolUse/PostToolUse hook command.
	ModeHook Mode = "hook-bridge"
)

// Invocation is a parsed helper-process invocation.
type Invocation struct {
	Mode   Mode
	Socket string
}

// ParseArgs inspects the plugin command line for helper-process flags.
func ParseArgs(args []string) (Invocation, bool, error) {
	if len(args) == 0 {
		return Invocation{Mode: ModeServer}, false, nil
	}
	for _, arg := range args {
		switch arg {
		case "--mcp-stdio-bridge":
			socket, err := socketFlag(args)
			return Invocation{Mode: ModeMCP, Socket: socket}, true, err
		case "--hook-bridge":
			socket, err := socketFlag(args)
			return Invocation{Mode: ModeHook, Socket: socket}, true, err
		}
	}
	return Invocation{Mode: ModeServer}, false, nil
}

// socketFlag extracts --socket from the argument list.
func socketFlag(args []string) (string, error) {
	set := flag.NewFlagSet("bridge", flag.ContinueOnError)
	set.SetOutput(io.Discard)
	socket := set.String("socket", "", "control socket path")
	_ = set.Parse(filterBridgeFlags(args))
	if *socket == "" {
		return "", fmt.Errorf("bridge mode requires --socket")
	}
	return *socket, nil
}

// filterBridgeFlags removes the mode selector so flag parsing sees only flags.
func filterBridgeFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--mcp-stdio-bridge" || arg == "--hook-bridge" {
			continue
		}
		out = append(out, arg)
	}
	return out
}

// Run executes a helper-process invocation.
func Run(inv Invocation) error {
	switch inv.Mode {
	case ModeMCP:
		return RunMCPStdio(inv.Socket, os.Stdin, os.Stdout)
	case ModeHook:
		return RunHookBridge(inv.Socket, os.Stdin, os.Stdout)
	default:
		return nil
	}
}
