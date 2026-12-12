package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// UpsertVars validates and atomically persists Input Variables into the target scope.
func (a *ConfigActor) UpsertVars(ctx context.Context, req *UpsertVarsReq) (*UpsertVarsResp, error) {
	if req == nil {
		return nil, errors.New("config: upsert vars request is nil")
	}
	scope, ns, runID, err := normalizeAndValidateScope(req.Scope, req.Namespace, req.RunID)
	if err != nil {
		return nil, err
	}

	normalized := make([]VarInput, 0, len(req.Entries))
	seenInBatch := make(map[string]bool, len(req.Entries))
	for _, entry := range req.Entries {
		if err := ValidateKeyName(entry.Name); err != nil {
			return nil, err
		}
		value, err := normalizeVarValue(entry.Value)
		if err != nil {
			return nil, fmt.Errorf("variable %q: %w", entry.Name, err)
		}
		if prevSensitive, dup := seenInBatch[entry.Name]; dup {
			if prevSensitive != entry.Sensitive {
				return nil, fmt.Errorf("%w: duplicate variable %q with conflicting sensitivity in request", ErrKindConflict, entry.Name)
			}
			return nil, fmt.Errorf("%w: duplicate variable %q in upsert request", ErrKindConflict, entry.Name)
		}
		seenInBatch[entry.Name] = entry.Sensitive
		normalized = append(normalized, VarInput{Name: entry.Name, Value: value, Sensitive: entry.Sensitive})
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	store, err := a.loadVarsStore(ctx)
	if err != nil {
		return nil, err
	}

	bucket := store.bucket(scope, ns, runID)
	for _, entry := range normalized {
		if existing, exists := bucket[entry.Name]; exists && existing.Sensitive && !entry.Sensitive {
			return nil, fmt.Errorf(
				"%w: variable %q in scope %q (%s) is sensitive; delete it before storing a non-sensitive value",
				ErrKindConflict,
				entry.Name,
				scope,
				scopeQualifier(scope, ns, runID),
			)
		}
	}

	now := time.Now().UTC()
	if bucket == nil {
		bucket = make(map[string]storedVar, len(normalized))
	}
	updated := make([]string, 0, len(normalized))
	for _, entry := range normalized {
		bucket[entry.Name] = storedVar{
			Value:     entry.Value,
			Sensitive: entry.Sensitive,
			UpdatedAt: now,
		}
		updated = append(updated, entry.Name)
	}
	sort.Strings(updated)
	store.setBucket(scope, ns, runID, bucket)

	if err := a.saveVarsStore(ctx, store); err != nil {
		return nil, err
	}
	return &UpsertVarsResp{Updated: updated}, nil
}

// DeleteVar removes one Input Variable from the target scope.
func (a *ConfigActor) DeleteVar(ctx context.Context, req *DeleteVarReq) (*DeleteVarResp, error) {
	if req == nil {
		return nil, errors.New("config: delete var request is nil")
	}
	scope, ns, runID, err := normalizeAndValidateScope(req.Scope, req.Namespace, req.RunID)
	if err != nil {
		return nil, err
	}
	if err := ValidateKeyName(req.Name); err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	store, err := a.loadVarsStore(ctx)
	if err != nil {
		return nil, err
	}

	bucket := store.bucket(scope, ns, runID)
	if _, exists := bucket[req.Name]; !exists {
		return &DeleteVarResp{Deleted: false}, nil
	}

	delete(bucket, req.Name)
	store.setBucket(scope, ns, runID, bucket)
	if err := a.saveVarsStore(ctx, store); err != nil {
		return nil, err
	}
	return &DeleteVarResp{Deleted: true}, nil
}

// ListVars returns name-sorted variable metadata for one scope. Sensitive values are never exposed:
// the returned VarEntryView.Value is nil so no value key reaches the wire.
func (a *ConfigActor) ListVars(ctx context.Context, req *ListVarsReq) (*ListVarsResp, error) {
	if req == nil {
		return nil, errors.New("config: list vars request is nil")
	}
	scope, ns, runID, err := normalizeAndValidateScope(req.Scope, req.Namespace, req.RunID)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	store, err := a.loadVarsStore(ctx)
	if err != nil {
		return nil, err
	}

	bucket := store.bucket(scope, ns, runID)
	vars := make([]VarEntryView, 0, len(bucket))
	for name, item := range bucket {
		view := VarEntryView{
			Name:      name,
			Sensitive: item.Sensitive,
			IsSet:     true,
			Scope:     scope,
			Namespace: ns,
			RunID:     runID,
			UpdatedAt: item.UpdatedAt,
		}
		if !item.Sensitive {
			view.Value = append(json.RawMessage(nil), item.Value...)
		}
		vars = append(vars, view)
	}
	sort.Slice(vars, func(i, j int) bool { return vars[i].Name < vars[j].Name })

	return &ListVarsResp{
		Scope:     scope,
		Namespace: ns,
		RunID:     runID,
		Vars:      vars,
	}, nil
}

// ResolveVarsForPlan overlays Global -> Namespace -> Run and reports the winning scope per name plus
// every name flagged sensitive in any applied tier.
func (a *ConfigActor) ResolveVarsForPlan(ctx context.Context, req *ResolveVarsForPlanReq) (*ResolveVarsForPlanResp, error) {
	if req == nil {
		return nil, errors.New("config: resolve vars for plan request is nil")
	}
	ns := NormalizeNamespace(req.Namespace)
	runID := strings.TrimSpace(req.RunID)

	a.mu.Lock()
	defer a.mu.Unlock()

	store, err := a.loadVarsStore(ctx)
	if err != nil {
		return nil, err
	}

	values := make(map[string]json.RawMessage)
	sourceScopes := make(map[string]Scope)
	sensitiveSet := make(map[string]struct{})
	apply := func(scope Scope, bucket map[string]storedVar) {
		for name, item := range bucket {
			values[name] = append(json.RawMessage(nil), item.Value...)
			sourceScopes[name] = scope
			if item.Sensitive {
				sensitiveSet[name] = struct{}{}
			}
		}
	}

	apply(ScopeGlobal, store.Global)
	if store.Namespaces != nil {
		apply(ScopeNamespace, store.Namespaces[ns])
	}
	if runID != "" && store.Runs != nil {
		apply(ScopeRun, store.Runs[runID])
	}

	return &ResolveVarsForPlanResp{
		Values:         values,
		SensitiveNames: sortedKeys(sensitiveSet),
		SourceScopes:   sourceScopes,
	}, nil
}

// normalizeVarValue trims, validates and compacts a JSON value, returning a fresh copy so the stored
// value never aliases the caller's buffer. The rejection error never echoes the value.
func normalizeVarValue(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, fmt.Errorf("%w: value must be a non-empty valid JSON document", ErrInvalidVarValue)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidVarValue, err)
	}
	return json.RawMessage(append([]byte(nil), compacted.Bytes()...)), nil
}

func (a *ConfigActor) loadVarsStore(ctx context.Context) (persistedVarsStore, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return persistedVarsStore{}, errors.New("config: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	exists, err := sm.Contains(ctx, varsStateKey)
	if err != nil {
		return persistedVarsStore{}, fmt.Errorf("config: check vars state: %w", err)
	}
	if !exists {
		return persistedVarsStore{}, nil
	}
	var doc persistedVarsStore
	if err := sm.Get(ctx, varsStateKey, &doc); err != nil {
		return persistedVarsStore{}, fmt.Errorf("config: load vars state: %w", err)
	}
	return doc.clone(), nil
}

func (a *ConfigActor) saveVarsStore(ctx context.Context, store persistedVarsStore) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("config: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sm.Set(ctx, varsStateKey, store.clone()); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("config: stage vars state: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("config: save vars state: %w", err)
	}
	return nil
}
