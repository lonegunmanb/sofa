package config

import (
	"encoding/json"
	"errors"
	"time"
)

const varsStateKey = "vars_store_v1"

// ErrInvalidVarValue indicates an input variable value is not a valid, non-empty JSON document.
var ErrInvalidVarValue = errors.New("config: invalid input variable JSON value")

// VarInput describes one Input Variable upsert item.
type VarInput struct {
	Name      string          `json:"name"`
	Value     json.RawMessage `json:"value"`
	Sensitive bool            `json:"sensitive"`
}

// VarEntryView is returned by ListVars. When Sensitive is true, Value MUST ALWAYS be nil/omitted.
type VarEntryView struct {
	Name      string          `json:"name"`
	Value     json.RawMessage `json:"value,omitempty"`
	Sensitive bool            `json:"sensitive"`
	IsSet     bool            `json:"is_set"`
	Scope     Scope           `json:"scope"`
	Namespace string          `json:"namespace,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// UpsertVarsReq upserts one or more Input Variables into a single scope.
type UpsertVarsReq struct {
	Scope     Scope      `json:"scope"`
	Namespace string     `json:"namespace,omitempty"`
	RunID     string     `json:"run_id,omitempty"`
	Entries   []VarInput `json:"entries"`
}

// UpsertVarsResp reports the sorted variable names written by UpsertVars.
type UpsertVarsResp struct {
	Updated []string `json:"updated,omitempty"`
}

// DeleteVarReq deletes a single Input Variable from the specified scope.
type DeleteVarReq struct {
	Scope     Scope  `json:"scope"`
	Namespace string `json:"namespace,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Name      string `json:"name"`
}

// DeleteVarResp reports whether the variable existed and was removed.
type DeleteVarResp struct {
	Deleted bool `json:"deleted"`
}

// ListVarsReq queries the Input Variables stored in one scope.
type ListVarsReq struct {
	Scope     Scope  `json:"scope"`
	Namespace string `json:"namespace,omitempty"`
	RunID     string `json:"run_id,omitempty"`
}

// ListVarsResp returns name-sorted variable views; sensitive entries carry no Value.
type ListVarsResp struct {
	Scope     Scope          `json:"scope"`
	Namespace string         `json:"namespace,omitempty"`
	RunID     string         `json:"run_id,omitempty"`
	Vars      []VarEntryView `json:"vars"`
}

// ResolveVarsForPlanReq merges Global -> Namespace -> Run for internal server-side plan compilation.
type ResolveVarsForPlanReq struct {
	Namespace string `json:"namespace,omitempty"`
	RunID     string `json:"run_id,omitempty"`
}

// ResolveVarsForPlanResp reports merged values, the winning scope per name and every sensitive name.
type ResolveVarsForPlanResp struct {
	Values         map[string]json.RawMessage `json:"values"`
	SensitiveNames []string                   `json:"sensitive_names,omitempty"`
	SourceScopes   map[string]Scope           `json:"source_scopes,omitempty"`
}

type storedVar struct {
	Value     json.RawMessage `json:"value"`
	Sensitive bool            `json:"sensitive"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type persistedVarsStore struct {
	Global     map[string]storedVar            `json:"global"`
	Namespaces map[string]map[string]storedVar `json:"namespaces,omitempty"`
	Runs       map[string]map[string]storedVar `json:"runs,omitempty"`
}

func cloneVarBucket(bucket map[string]storedVar) map[string]storedVar {
	if len(bucket) == 0 {
		return nil
	}
	out := make(map[string]storedVar, len(bucket))
	for name, item := range bucket {
		out[name] = storedVar{
			Value:     append(json.RawMessage(nil), item.Value...),
			Sensitive: item.Sensitive,
			UpdatedAt: item.UpdatedAt,
		}
	}
	return out
}

func (s persistedVarsStore) clone() persistedVarsStore {
	out := persistedVarsStore{Global: cloneVarBucket(s.Global)}
	if len(s.Namespaces) > 0 {
		out.Namespaces = make(map[string]map[string]storedVar, len(s.Namespaces))
		for ns, bucket := range s.Namespaces {
			if cloned := cloneVarBucket(bucket); cloned != nil {
				out.Namespaces[ns] = cloned
			}
		}
	}
	if len(s.Runs) > 0 {
		out.Runs = make(map[string]map[string]storedVar, len(s.Runs))
		for runID, bucket := range s.Runs {
			if cloned := cloneVarBucket(bucket); cloned != nil {
				out.Runs[runID] = cloned
			}
		}
	}
	return out
}

func (s persistedVarsStore) bucket(scope Scope, ns, runID string) map[string]storedVar {
	switch scope {
	case ScopeGlobal:
		return s.Global
	case ScopeNamespace:
		if s.Namespaces == nil {
			return nil
		}
		return s.Namespaces[ns]
	case ScopeRun:
		if s.Runs == nil {
			return nil
		}
		return s.Runs[runID]
	default:
		return nil
	}
}

func (s *persistedVarsStore) setBucket(scope Scope, ns, runID string, bucket map[string]storedVar) {
	switch scope {
	case ScopeGlobal:
		s.Global = bucket
	case ScopeNamespace:
		if len(bucket) == 0 {
			if s.Namespaces != nil {
				delete(s.Namespaces, ns)
			}
			return
		}
		if s.Namespaces == nil {
			s.Namespaces = make(map[string]map[string]storedVar)
		}
		s.Namespaces[ns] = bucket
	case ScopeRun:
		if len(bucket) == 0 {
			if s.Runs != nil {
				delete(s.Runs, runID)
			}
			return
		}
		if s.Runs == nil {
			s.Runs = make(map[string]map[string]storedVar)
		}
		s.Runs[runID] = bucket
	}
}
