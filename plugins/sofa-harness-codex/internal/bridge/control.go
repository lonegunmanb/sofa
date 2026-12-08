// Package bridge implements the two helper processes codex spawns: the MCP
// stdio server that exposes sofa host tools, and the PreToolUse/PostToolUse
// hook command that asks the sofa host for permission.
package bridge

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/lonegunmanb/sofa-harness-codex/internal/serverproto"
)

// controlRequest is re-exported for the bridge processes.
type controlRequest = serverproto.Request

// controlResponse is re-exported for the bridge processes.
type controlResponse = serverproto.Response

// call sends one control frame to the plugin and reads the reply.
func call(socket string, req controlRequest) (controlResponse, error) {
	var resp controlResponse
	conn, err := net.DialTimeout("unix", socket, 30*time.Second)
	if err != nil {
		return resp, fmt.Errorf("dial control socket %s: %w", socket, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(24 * time.Hour)); err != nil {
		return resp, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	writer := bufio.NewWriter(conn)
	if _, err := writer.Write(append(payload, '\n')); err != nil {
		return resp, err
	}
	if err := writer.Flush(); err != nil {
		return resp, err
	}
	reader := bufio.NewReaderSize(conn, 1<<20)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return resp, fmt.Errorf("read control reply: %w", err)
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return resp, fmt.Errorf("decode control reply: %w", err)
	}
	if resp.Error != "" {
		return resp, fmt.Errorf("%s", resp.Error)
	}
	return resp, nil
}
