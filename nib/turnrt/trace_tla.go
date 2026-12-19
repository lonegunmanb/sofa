//go:build with_tla

package turnrt

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

const traceEnabled = true

var traceMu sync.Mutex

// EmitTransitionTrace writes one NDJSON transition record to
// $SOFA_TLA_TRACE_FILE (append mode) or stderr when unset.
func EmitTransitionTrace(machineType, machineID, action string, fields ...any) {
	record := map[string]any{
		"machine_type": machineType,
		"machine_id":   machineID,
		"action":       action,
	}
	if len(fields) > 0 {
		pairs := make(map[string]any, (len(fields)+1)/2)
		for index := 0; index+1 < len(fields); index += 2 {
			pairs[fmt.Sprint(fields[index])] = fields[index+1]
		}
		record["fields"] = pairs
	}
	line, err := json.Marshal(record)
	if err != nil {
		return
	}
	line = append(line, '\n')

	traceMu.Lock()
	defer traceMu.Unlock()
	if path := os.Getenv("SOFA_TLA_TRACE_FILE"); path != "" {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		_, _ = file.Write(line)
		_ = file.Close()
		return
	}
	_, _ = os.Stderr.Write(line)
}
