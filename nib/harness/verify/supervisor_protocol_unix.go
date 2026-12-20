//go:build !windows

package verify

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

const (
	supervisorModeEnv      = "SOFA_VERIFY_SUPERVISOR"
	supervisorConfigEnv    = "SOFA_VERIFY_SUPERVISOR_CONFIG"
	supervisorControlFD    = 3
	supervisorStatusFD     = 4
	supervisorEventStarted = "started"
	supervisorEventStart   = "start_error"
	supervisorEventExit    = "exit"
)

type supervisorConfig struct {
	Path string   `json:"path"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
}

type supervisorEvent struct {
	Event             string `json:"event"`
	PID               int    `json:"pid,omitempty"`
	Error             string `json:"error,omitempty"`
	Exited            bool   `json:"exited,omitempty"`
	ExitCode          int    `json:"exit_code,omitempty"`
	WaitErr           string `json:"wait_err,omitempty"`
	ForcedKill        bool   `json:"forced_kill,omitempty"`
	DescendantsKilled bool   `json:"descendants_killed,omitempty"`
	CleanupErr        string `json:"cleanup_err,omitempty"`
}

func encodeSupervisorConfig(cfg supervisorConfig) (string, error) {
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encode supervisor config: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func decodeSupervisorConfig(raw string) (supervisorConfig, error) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return supervisorConfig{}, fmt.Errorf("decode supervisor config: %w", err)
	}
	var cfg supervisorConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return supervisorConfig{}, fmt.Errorf("parse supervisor config: %w", err)
	}
	if cfg.Path == "" {
		return supervisorConfig{}, fmt.Errorf("supervisor config missing executable path")
	}
	return cfg, nil
}
