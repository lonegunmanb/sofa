package domain

import (
	"fmt"
	"strings"
)

func appendUniqueStrings(base []string, values ...string) []string {
	out := cloneStrings(base)
	for _, value := range values {
		if value == "" || containsString(out, value) {
			continue
		}
		out = append(out, value)
	}
	return out
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func slotIDExists(slots []InFlightSlot, id string) bool {
	for _, slot := range slots {
		if slot.SlotID == id {
			return true
		}
	}
	return false
}

func nextSlotID(slots []InFlightSlot, obs ToolObservation) string {
	if id := strings.TrimSpace(obs.ToolCallID); id != "" {
		candidate := "id:" + id
		if !slotIDExists(slots, candidate) {
			return candidate
		}
	}
	for sequence := len(slots) + 1; ; sequence++ {
		candidate := fmt.Sprintf("slot-%d", sequence)
		if !slotIDExists(slots, candidate) {
			return candidate
		}
	}
}

func matchByToolCallID(slots []InFlightSlot, callID string) (int, bool) {
	trimmed := strings.TrimSpace(callID)
	if trimmed == "" {
		return -1, false
	}
	found := -1
	for i, slot := range slots {
		if slot.Completed || !containsString(slot.BoundIDs, trimmed) {
			continue
		}
		if found >= 0 {
			return -1, false
		}
		found = i
	}
	return found, found >= 0
}

func updateSlotState(slot InFlightSlot, obs ToolObservation) InFlightSlot {
	if callID := strings.TrimSpace(obs.ToolCallID); callID != "" {
		slot.BoundIDs = appendUniqueStrings(slot.BoundIDs, callID)
	}
	switch obs.Kind {
	case ObservationKindPreTool, ObservationKindPermission:
		slot.Approved = true
	case ObservationKindStreamStart:
		slot.Approved = true
		slot.StreamStarted = true
	case ObservationKindStreamComplete:
		slot.Approved = true
		slot.Completed = true
	}
	if obs.ReadOnlyReservation {
		slot.ReadOnlyReservationHeld = true
	}
	return slot
}

func fingerprintsFor(manifest ToolManifest, obs ToolObservation, workDir string, category Category, family string) []SubjectFingerprint {
	spec := LookupTool(manifest, obs.ToolName)
	keys := append(cloneStrings(spec.PathArgKeys), obs.PathArgKeys...)
	original := ExtractSubject(category, family, obs.ArgumentsJSON, keys, workDir)
	if len(obs.ModifiedArgumentsJSON) == 0 {
		return []SubjectFingerprint{original}
	}
	modified := ExtractSubject(category, family, obs.ModifiedArgumentsJSON, keys, workDir)
	return []SubjectFingerprint{original, modified}
}

func subjectKeysOf(fingerprints []SubjectFingerprint) []string {
	var keys []string
	for _, fingerprint := range fingerprints {
		keys = appendUniqueStrings(keys, fingerprint.PrimarySubjectKey)
	}
	return keys
}

func argumentHashesOf(fingerprints []SubjectFingerprint) []string {
	var hashes []string
	for _, fingerprint := range fingerprints {
		hashes = appendUniqueStrings(hashes, fingerprint.ArgumentHash)
	}
	return hashes
}

func slotMatchesKeys(slot InFlightSlot, keys []string) bool {
	for _, key := range keys {
		if key != "" && containsString(slot.SubjectKeys, key) {
			return true
		}
	}
	return false
}

func allowsCrossChannelStreamAlias(slot InFlightSlot, obs ToolObservation) bool {
	if obs.Kind != ObservationKindStreamStart || !slot.Approved ||
		slot.StreamStarted || slot.Completed {
		return false
	}
	return obs.Channel == ObservationChannelStream ||
		obs.Channel == ObservationChannelUnknown
}

func hasConflictingKnownID(slot InFlightSlot, obs ToolObservation) bool {
	trimmed := strings.TrimSpace(obs.ToolCallID)
	if trimmed == "" || len(slot.BoundIDs) == 0 {
		return false
	}
	if containsString(slot.BoundIDs, trimmed) {
		return false
	}
	return !allowsCrossChannelStreamAlias(slot, obs)
}

func subjectCandidates(slots []InFlightSlot, category Category, family string, keys []string, obs ToolObservation) []int {
	var candidates []int
	for i, slot := range slots {
		if slot.Completed ||
			hasConflictingKnownID(slot, obs) ||
			normalizeCategory(slot.EffectiveCategory) != category ||
			CanonicalToolFamily(slot.CanonicalToolFamily) != family {
			continue
		}
		if !slotMatchesKeys(slot, keys) {
			continue
		}
		candidates = append(candidates, i)
	}
	if len(candidates) < 2 {
		return candidates
	}
	return preferLifecycleCandidate(slots, candidates, obs.Kind)
}

func preferLifecycleCandidate(slots []InFlightSlot, candidates []int, kind ObservationKind) []int {
	preferred := make([]int, 0, len(candidates))
	for _, index := range candidates {
		started := slots[index].StreamStarted
		switch kind {
		case ObservationKindStreamComplete:
			if started {
				preferred = append(preferred, index)
			}
		case ObservationKindStreamStart:
			if !started {
				preferred = append(preferred, index)
			}
		default:
			preferred = append(preferred, index)
		}
	}
	if len(preferred) == 0 {
		return candidates
	}
	return preferred
}

func uniqueEmptySubjectCandidate(slots []InFlightSlot, category Category, family string, obs ToolObservation) (int, bool) {
	found := -1
	for i, slot := range slots {
		if slot.Completed || slot.StreamStarted || !slot.Approved || !slot.ExpectsStreamStart ||
			hasConflictingKnownID(slot, obs) ||
			normalizeCategory(slot.EffectiveCategory) != category ||
			CanonicalToolFamily(slot.CanonicalToolFamily) != family {
			continue
		}
		if found >= 0 {
			return -1, false
		}
		found = i
	}
	return found, found >= 0
}

func bindFingerprints(slot InFlightSlot, fingerprints []SubjectFingerprint) InFlightSlot {
	slot.SubjectKeys = appendUniqueStrings(slot.SubjectKeys, subjectKeysOf(fingerprints)...)
	slot.ArgumentHashes = appendUniqueStrings(slot.ArgumentHashes, argumentHashesOf(fingerprints)...)
	return slot
}

func newSlotFromObservation(slots []InFlightSlot, manifest ToolManifest, obs ToolObservation, category Category, family string, workDir string) InFlightSlot {
	spec := LookupTool(manifest, obs.ToolName)
	fingerprints := fingerprintsFor(manifest, obs, workDir, category, family)
	slot := InFlightSlot{
		SlotID:                  nextSlotID(slots, obs),
		ToolName:                obs.ToolName,
		EffectiveCategory:       category,
		CanonicalToolFamily:     family,
		ExpectsStreamStart:      spec.ExpectsStreamStart,
		ApprovedStep:            obs.ApprovedStep,
		ModelStepSeq:            obs.ModelStepSeq,
		ReadOnlyReservationHeld: obs.ReadOnlyReservation,
		HostTool:                spec.IsHost,
		RequiresNonHostDrain:    spec.RequiresNonHostDrain,
		SubagentID:              obs.SubagentID,
	}
	slot = updateSlotState(slot, obs)
	slot = bindFingerprints(slot, fingerprints)
	return slot
}

func tier2Match(slots []InFlightSlot, category Category, family string, keys []string, obs ToolObservation) (int, bool, string) {
	if len(keys) > 0 {
		candidates := subjectCandidates(slots, category, family, keys, obs)
		if len(candidates) != 1 {
			return -1, false, ""
		}
		return candidates[0], true, "tier2_subject_fingerprint"
	}
	if obs.Kind != ObservationKindStreamStart {
		return -1, false, ""
	}
	index, ok := uniqueEmptySubjectCandidate(slots, category, family, obs)
	if !ok {
		return -1, false, ""
	}
	return index, true, "tier2_empty_subject_unique_fallback"
}

func createIndependentSlot(slots []InFlightSlot, manifest ToolManifest, obs ToolObservation, category Category, family string, workDir string) ([]InFlightSlot, CorrelationResult) {
	slot := newSlotFromObservation(slots, manifest, obs, category, family, workDir)
	out := cloneSlots(slots)
	out = append(out, slot)
	return out, CorrelationResult{
		Created: true,
		SlotID:  slot.SlotID,
		Tier:    MatchTierNone,
		Slot:    cloneSlot(slot),
		Reason:  "independent_slot_no_steal",
	}
}

// CorrelateObservation performs Tier-1 ID short-circuiting, then Tier-2 subject
// matching, and finally conservative Tier-3 independent creation or orphan
// completion ignoring. Tier-1 never parses arguments.
func CorrelateObservation(tg TurnGateDomain, slots []InFlightSlot, obs ToolObservation) ([]InFlightSlot, CorrelationResult) {
	manifest := normalizeManifest(tg.Manifest)
	workDir := obs.WorkDir
	if strings.TrimSpace(workDir) == "" {
		workDir = tg.WorkDir
	}
	out := cloneSlots(slots)
	if index, ok := matchByToolCallID(out, obs.ToolCallID); ok {
		updated := updateSlotState(cloneSlot(out[index]), obs)
		out[index] = updated
		return out, CorrelationResult{
			Matched: true,
			SlotID:  updated.SlotID,
			Tier:    MatchTierID,
			Slot:    cloneSlot(updated),
			Reason:  "tier1_tool_call_id_short_circuit",
		}
	}
	spec := LookupTool(manifest, obs.ToolName)
	category := MergeCategory(spec.Category, obs.Category)
	family := CanonicalToolFamily(obs.ToolName)
	fingerprints := fingerprintsFor(manifest, obs, workDir, category, family)
	keys := subjectKeysOf(fingerprints)
	index, matched, reason := tier2Match(out, category, family, keys, obs)
	if matched {
		updated := updateSlotState(cloneSlot(out[index]), obs)
		updated = bindFingerprints(updated, fingerprints)
		out[index] = updated
		return out, CorrelationResult{
			Matched: true,
			SlotID:  updated.SlotID,
			Tier:    MatchTierSubject,
			Slot:    cloneSlot(updated),
			Reason:  reason,
		}
	}
	if obs.Kind == ObservationKindStreamComplete {
		return out, CorrelationResult{
			IgnoredOrphan: true,
			Tier:          MatchTierNone,
			Reason:        "orphan_completion_no_steal",
		}
	}
	return createIndependentSlot(out, manifest, obs, category, family, workDir)
}

// BindModifiedArguments dual-binds both the original and rewritten argument
// subjects onto an existing slot.
func BindModifiedArguments(manifest ToolManifest, slot InFlightSlot, oldArgs, newArgs []byte, workDir string) InFlightSlot {
	cleanManifest := normalizeManifest(manifest)
	updated := cloneSlot(slot)
	category := updated.EffectiveCategory
	family := updated.CanonicalToolFamily
	if category == "" || family == "" {
		spec := LookupTool(cleanManifest, updated.ToolName)
		if category == "" {
			category = spec.Category
		}
		if family == "" {
			family = CanonicalToolFamily(updated.ToolName)
		}
	}
	spec := LookupTool(cleanManifest, updated.ToolName)
	oldFingerprint := ExtractSubject(category, family, oldArgs, spec.PathArgKeys, workDir)
	newFingerprint := ExtractSubject(category, family, newArgs, spec.PathArgKeys, workDir)
	return bindFingerprints(updated, []SubjectFingerprint{oldFingerprint, newFingerprint})
}
