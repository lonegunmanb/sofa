package runtime

import (
	"fmt"
	"maps"
	"slices"
	"unicode/utf8"
)

func requireValidUTF8(field, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("invalid UTF-8 in %s", field)
	}
	return nil
}

func requireValidUTF8Slice(field string, values []string) error {
	for i, value := range values {
		if !utf8.ValidString(value) {
			return fmt.Errorf("invalid UTF-8 in %s[%d]", field, i)
		}
	}
	return nil
}

func requireValidUTF8Map(field string, values map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !utf8.ValidString(key) {
			return fmt.Errorf("invalid UTF-8 in %s key", field)
		}
		if !utf8.ValidString(values[key]) {
			return fmt.Errorf("invalid UTF-8 in %s value", field)
		}
	}
	return nil
}

func validateSessionConfig(cfg SessionConfig) error {
	checks := []struct {
		field string
		value string
	}{
		{field: "session_id", value: cfg.SessionID},
		{field: "resume_session_id", value: cfg.ResumeSessionID},
		{field: "fork_from_session_id", value: cfg.ForkFromSessionID},
		{field: "model", value: cfg.Model},
		{field: "profile", value: cfg.Profile},
		{field: "reasoning_effort", value: cfg.ReasoningEffort},
		{field: "working_directory", value: cfg.WorkingDirectory},
		{field: "session_store_directory", value: cfg.SessionStoreDirectory},
		{field: "permission_mode", value: cfg.PermissionMode},
	}
	for _, check := range checks {
		if err := requireValidUTF8(check.field, check.value); err != nil {
			return err
		}
	}
	if err := requireValidUTF8Map("harness_env", cfg.HarnessEnv); err != nil {
		return err
	}
	if err := validateProviderConfig(cfg.Provider); err != nil {
		return err
	}
	if err := requireValidUTF8Slice("available_tools", cfg.AvailableTools.Names); err != nil {
		return err
	}
	if err := requireValidUTF8Slice("excluded_tools", cfg.ExcludedTools.Names); err != nil {
		return err
	}
	if err := requireValidUTF8Slice("skill_directories", cfg.SkillDirectories); err != nil {
		return err
	}
	if err := requireValidUTF8Slice("skills", cfg.Skills); err != nil {
		return err
	}
	if err := requireValidUTF8Slice("disabled_skills", cfg.DisabledSkills); err != nil {
		return err
	}
	for i := range cfg.HostTools {
		if err := requireValidUTF8(fmt.Sprintf("host_tools[%d].name", i), cfg.HostTools[i].Name); err != nil {
			return err
		}
	}
	for i := range cfg.MCPServers {
		if err := validateMCPServerConfig(i, cfg.MCPServers[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateProviderConfig(cfg *ProviderConfig) error {
	if cfg == nil {
		return nil
	}
	checks := []struct {
		field string
		value string
	}{
		{field: "provider.type", value: cfg.Type},
		{field: "provider.base_url", value: cfg.BaseURL},
		{field: "provider.wire_api", value: cfg.WireAPI},
		{field: "provider.transport", value: cfg.Transport},
		{field: "provider.model_id", value: cfg.ModelID},
		{field: "provider.wire_model", value: cfg.WireModel},
		{field: "provider.api_key", value: cfg.APIKey},
		{field: "provider.bearer_token", value: cfg.BearerToken},
	}
	for _, check := range checks {
		if err := requireValidUTF8(check.field, check.value); err != nil {
			return err
		}
	}
	return requireValidUTF8Map("provider.headers", cfg.Headers)
}

func validateMCPServerConfig(index int, cfg MCPServerConfig) error {
	prefix := fmt.Sprintf("mcp_servers[%d]", index)
	if err := requireValidUTF8(prefix+".name", cfg.Name); err != nil {
		return err
	}
	if err := requireValidUTF8Slice(prefix+".tools", cfg.Tools); err != nil {
		return err
	}
	if cfg.HTTP != nil {
		if err := requireValidUTF8(prefix+".http.url", cfg.HTTP.URL); err != nil {
			return err
		}
		if err := requireValidUTF8Map(prefix+".http.headers", cfg.HTTP.Headers); err != nil {
			return err
		}
	}
	if cfg.Stdio != nil {
		if err := requireValidUTF8(prefix+".stdio.command", cfg.Stdio.Command); err != nil {
			return err
		}
		if err := requireValidUTF8Slice(prefix+".stdio.args", cfg.Stdio.Args); err != nil {
			return err
		}
		if err := requireValidUTF8Map(prefix+".stdio.env", cfg.Stdio.Env); err != nil {
			return err
		}
		if err := requireValidUTF8(prefix+".stdio.working_directory", cfg.Stdio.WorkingDirectory); err != nil {
			return err
		}
	}
	return nil
}

func validateReadMCPResource(sessionID, serverName, uri string) error {
	checks := []struct {
		field string
		value string
	}{
		{field: "session_id", value: sessionID},
		{field: "server_name", value: serverName},
		{field: "uri", value: uri},
	}
	for _, check := range checks {
		if err := requireValidUTF8(check.field, check.value); err != nil {
			return err
		}
	}
	return nil
}

func validateAbortTurn(sessionID, turnID string) error {
	if err := requireValidUTF8("session_id", sessionID); err != nil {
		return err
	}
	return requireValidUTF8("turn_id", turnID)
}

func validateSessionID(sessionID string) error {
	return requireValidUTF8("session_id", sessionID)
}
