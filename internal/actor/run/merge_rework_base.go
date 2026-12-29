package run

import (
	"slices"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/zclconf/go-cty/cty"
)

// declaredUpstreamRef identifies the code-producing block a node declares as its upstream.
type declaredUpstreamRef struct {
	kind     string
	address  string
	ref      string
	sha      string
	deferred bool
}

func (r declaredUpstreamRef) empty() bool {
	return r.kind == "" && r.address == "" && r.ref == "" && r.sha == ""
}

// planResolved reports whether the archived plan value carries enough identity to compare this
// declared upstream with another block without runtime resolution. A worker/merge/serialized_worker
// block is identified by its address even when its work_branch/commit_sha are only known at apply
// time. A fallback `{ source, ref }` object whose `ref` is deferred (or a wholly unknown expression)
// is not plan-resolved.
func (r declaredUpstreamRef) planResolved() bool {
	if r.empty() || r.deferred {
		return false
	}
	switch r.kind {
	case "worker", "merge", "serialized_worker":
		return r.address != ""
	case "source":
		return r.ref != "" || r.sha != ""
	default:
		return r.ref != "" || r.sha != ""
	}
}

// sameBlock reports whether two declared upstream references point at the same base.
func (r declaredUpstreamRef) sameBlock(other declaredUpstreamRef) bool {
	if r.empty() || other.empty() {
		return false
	}
	if r.kind != other.kind || r.address != other.address {
		return false
	}
	if r.ref != "" && other.ref != "" && r.ref != other.ref {
		return false
	}
	if r.sha != "" && other.sha != "" && r.sha != other.sha {
		return false
	}
	return true
}

// mergeReworkSourceIsMultiHop reports whether a merge source worker declares a different upstream
// base than the merge itself. Single-hop sources share the merge upstream and keep advancing to the
// merge tip on rework; multi-hop sources must preserve their own base.
//
// The archived plan is authoritative when both sides are plan-resolved. Apply-time upstream
// expressions (for example `{ source = source.repo, ref = worker.a.work_branch }`) do not carry
// the resolved pair in the archived cty value, so topology falls back to the resolved runtime pair
// persisted on the source and merge records.
func mergeReworkSourceIsMultiHop(st *persistedRunState, root *plan.Plan, mergeAddr, sourceAddr string) bool {
	if root != nil {
		mergeNode := findPlanNodeCanon(root, mergeAddr, false)
		sourceNode := findPlanNodeCanon(root, sourceAddr, true)
		mergeRef, mergeOK := declaredUpstreamFromNode(mergeNode, mergeAddr)
		sourceRef, sourceOK := declaredUpstreamFromNode(sourceNode, sourceAddr)
		if mergeOK && sourceOK && mergeRef.planResolved() && sourceRef.planResolved() {
			return !sourceRef.sameBlock(mergeRef)
		}
	}
	return mergeReworkRuntimeSourceIsMultiHop(st, mergeAddr, sourceAddr)
}

func mergeReworkSourcePreservesDeclaredBase(st *persistedRunState, loaded *plan.LoadedArchive, mergeAddr, sourceAddr string) bool {
	var root *plan.Plan
	if loaded != nil {
		root = loaded.Plan
	}
	return mergeReworkSourceIsMultiHop(st, root, mergeAddr, sourceAddr)
}

// mergeReworkRuntimeSourceIsMultiHop classifies a source whose archived upstream could not be
// resolved at plan time. The source's persisted (BasedSource, BaseSHA) is the pair the apply-time
// expression actually resolved to; the merge's persisted pair is its declared upstream. A source
// pair matching the merge target is a previous single-hop rework override, not a declared upstream.
func mergeReworkRuntimeSourceIsMultiHop(st *persistedRunState, mergeAddr, sourceAddr string) bool {
	if st == nil {
		return false
	}
	mergeRec := findStateRecordByCanonical(st, mergeAddr)
	srcRec := findStateRecordByCanonical(st, sourceAddr)
	if mergeRec == nil || srcRec == nil {
		return false
	}
	srcBased := strings.TrimSpace(srcRec.BasedSource)
	srcSHA := strings.TrimSpace(srcRec.BaseSHA)
	if srcBased == "" && srcSHA == "" {
		// No materialized pair to preserve: keep the historical single-hop behavior.
		return false
	}
	mergeTarget := strings.TrimSpace(mergeRec.TargetBranch)
	if mergeTarget != "" && srcBased != "" && normalizeRefName(srcBased) == normalizeRefName(mergeTarget) {
		// A source worker cannot declare the merge's own target branch (that would be a cycle);
		// matching it means a previous single-hop rework advanced the pair.
		return false
	}
	mergeBased := strings.TrimSpace(mergeRec.BasedSource)
	mergeSHA := strings.TrimSpace(mergeRec.BaseSHA)
	if mergeBased == "" && mergeSHA == "" {
		// Without the merge's resolved upstream we cannot prove the source is single-hop.
		// Preserve the source's materialized pair rather than risk dropping its commits.
		return true
	}
	if srcBased != "" && mergeBased != "" && normalizeRefName(srcBased) != normalizeRefName(mergeBased) {
		return true
	}
	if srcSHA != "" && mergeSHA != "" && srcSHA != mergeSHA {
		return true
	}
	return false
}

// mergeReworkBasePair returns the (BaseSHA, BasedSource) override a merge rework must apply to
// its source. Single-hop sources advance to the merge tip as before; multi-hop sources keep their
// declared upstream pair so an ancestor or sibling merge tip never drops their own commits.
func mergeReworkBasePair(st *persistedRunState, loaded *plan.LoadedArchive, mergeAddr, sourceAddr, latestTip, targetSource string) (string, string) {
	if mergeReworkSourcePreservesDeclaredBase(st, loaded, mergeAddr, sourceAddr) {
		if basedSource, baseSHA, ok := declaredSourceBasePair(st, loaded, sourceAddr); ok {
			return baseSHA, basedSource
		}
		// Safe fallback: leave the source's existing pair untouched instead of writing a
		// half-pair or downgrading it to the merge tip.
		return "", ""
	}
	latestTip = strings.TrimSpace(latestTip)
	targetSource = strings.TrimSpace(targetSource)
	if latestTip == "" || targetSource == "" {
		return "", ""
	}
	return latestTip, targetSource
}

// declaredSourceBasePair resolves the (BasedSource, BaseSHA) pair a source worker should keep
// when merge rework must not downgrade it to the merge tip.
func declaredSourceBasePair(st *persistedRunState, loaded *plan.LoadedArchive, sourceAddr string) (string, string, bool) {
	if st == nil {
		return "", "", false
	}
	if loaded != nil && loaded.Plan != nil {
		if node := findPlanNodeCanon(loaded.Plan, sourceAddr, true); node != nil {
			if ref, ok := declaredUpstreamFromNode(node, sourceAddr); ok && ref.planResolved() {
				if basedSource, baseSHA, published := expectedRuntimeBasePair(st, ref); published {
					return basedSource, baseSHA, true
				}
			}
		}
	}
	return persistedSourceBasePair(st, sourceAddr)
}

func persistedSourceBasePair(st *persistedRunState, sourceAddr string) (string, string, bool) {
	if st == nil {
		return "", "", false
	}
	rec := findStateRecordByCanonical(st, sourceAddr)
	if rec == nil {
		return "", "", false
	}
	basedSource := strings.TrimSpace(rec.BasedSource)
	baseSHA := strings.TrimSpace(rec.BaseSHA)
	if basedSource != "" && baseSHA != "" {
		return basedSource, baseSHA, true
	}
	return "", "", false
}

// expectedRuntimeBasePair returns the published pair exposed by a declared upstream block.
func expectedRuntimeBasePair(st *persistedRunState, ref declaredUpstreamRef) (string, string, bool) {
	if st == nil || ref.address == "" {
		return "", "", false
	}
	switch ref.kind {
	case "worker", "merge", "serialized_worker":
		rec := findStateRecordByCanonical(st, ref.address)
		if rec == nil {
			return "", "", false
		}
		basedSource := nonEmptyString(rec.WorkBranch, rec.TargetBranch, rec.CandidateBranch)
		baseSHA := nonEmptyString(rec.CommitSHA, rec.LatestTargetSHA)
		if basedSource == "" || baseSHA == "" {
			return "", "", false
		}
		return basedSource, baseSHA, true
	default:
		return "", "", false
	}
}

func findStateRecordByCanonical(st *persistedRunState, addr string) *nodeStateRecord {
	if st == nil || addr == "" {
		return nil
	}
	if rec := st.Nodes[addr]; rec != nil {
		return rec
	}
	keys := make([]string, 0, len(st.Nodes))
	for key := range st.Nodes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		rec := st.Nodes[key]
		if rec != nil && strings.TrimSpace(rec.CanonicalAddress) == addr {
			return rec
		}
	}
	return nil
}

// declaredUpstreamFromNode extracts the declared upstream block reference for a plan node or an
// expanded dynamic/serialized instance.
func declaredUpstreamFromNode(n *plan.NodeSpec, instanceAddr string) (declaredUpstreamRef, bool) {
	if n == nil || n.Config == cty.NilVal {
		return declaredUpstreamRef{}, false
	}
	cfg, _ := n.Config.UnmarkDeep()
	if cfg.IsNull() || !cfg.IsKnown() || !cfg.Type().IsObjectType() {
		return declaredUpstreamRef{}, false
	}
	if key, ok := instanceKeyFromAddr(instanceAddr); ok && cfg.Type().HasAttribute("workers") {
		workers := cfg.GetAttr("workers")
		if elem, found := serializedWorkerElementByName(workers, key); found {
			if ref, ok := declaredUpstreamFromConfig(elem); ok {
				return ref, true
			}
		}
	}
	return declaredUpstreamFromConfig(cfg)
}

func declaredUpstreamFromConfig(cfg cty.Value) (declaredUpstreamRef, bool) {
	cfg, _ = cfg.UnmarkDeep()
	if cfg.IsNull() || !cfg.IsKnown() || !cfg.Type().IsObjectType() {
		return declaredUpstreamRef{}, false
	}
	if cfg.Type().HasAttribute("upstream") {
		if ref, ok := declaredUpstreamFromValue(cfg.GetAttr("upstream")); ok {
			return ref, true
		}
	}
	if ref, ok := declaredUpstreamFromAttributes(cfg); ok {
		return ref, true
	}
	if strings.TrimSpace(readCtyStringAttr(cfg, "upstream_expr")) != "" {
		return declaredUpstreamRef{deferred: true}, true
	}
	return declaredUpstreamRef{}, false
}

func declaredUpstreamFromValue(val cty.Value) (declaredUpstreamRef, bool) {
	if val == cty.NilVal {
		return declaredUpstreamRef{}, false
	}
	v, _ := val.UnmarkDeep()
	if v.IsNull() || !v.IsKnown() || !v.Type().IsObjectType() {
		return declaredUpstreamRef{}, false
	}
	attrs := v.Type().AttributeTypes()
	if _, hasKind := attrs["kind"]; hasKind {
		ref := declaredUpstreamRef{
			kind:    readCtyStringAttr(v, "kind"),
			address: readCtyStringAttr(v, "address"),
			ref:     firstTrimmed(readCtyStringAttr(v, "work_branch"), readCtyStringAttr(v, "branch"), readCtyStringAttr(v, "ref")),
			sha:     readCtyStringAttr(v, "commit_sha"),
		}
		if !ref.empty() {
			return ref, true
		}
	}
	if _, hasSource := attrs["source"]; hasSource {
		src, _ := v.GetAttr("source").UnmarkDeep()
		if src.IsKnown() && !src.IsNull() && src.Type().IsObjectType() {
			refVal := cty.NilVal
			if _, hasRef := attrs["ref"]; hasRef {
				refVal = v.GetAttr("ref")
			}
			refKnown := refVal != cty.NilVal && refVal.IsKnown() && !refVal.IsNull() && refVal.Type().Equals(cty.String)
			refStr := ""
			if refKnown {
				refStr = strings.TrimSpace(refVal.AsString())
			}
			ref := declaredUpstreamRef{
				kind:     readCtyStringAttr(src, "kind"),
				address:  readCtyStringAttr(src, "address"),
				ref:      refStr,
				sha:      readCtyStringAttr(src, "commit_sha"),
				deferred: !refKnown || refStr == "",
			}
			if !ref.empty() {
				return ref, true
			}
		}
	}
	return declaredUpstreamRef{}, false
}

func declaredUpstreamFromAttributes(cfg cty.Value) (declaredUpstreamRef, bool) {
	refString := readCtyStringAttr(cfg, "upstream_ref")
	sha := readCtyStringAttr(cfg, "upstream_commit_sha")
	if refString == "" && sha == "" {
		return declaredUpstreamRef{}, false
	}
	return declaredUpstreamRef{ref: refString, sha: sha}, true
}

func firstTrimmed(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// rerunTargetHasStaleMergeReworkBase reports whether an explicit rerun target carries a base pair
// that no longer matches its declared upstream and therefore must be cleared for re-derivation.
func rerunTargetHasStaleMergeReworkBase(st *persistedRunState, root *plan.Plan, targetAddr string) bool {
	if st == nil || root == nil {
		return false
	}
	rec := findStateRecordByCanonical(st, targetAddr)
	if rec == nil || rec.BasePairPinned {
		return false
	}
	if strings.TrimSpace(rec.BasedSource) == "" && strings.TrimSpace(rec.BaseSHA) == "" {
		return false
	}
	node := findPlanNodeCanon(root, targetAddr, true)
	ref, ok := declaredUpstreamFromNode(node, targetAddr)
	if !ok || ref.empty() {
		return false
	}
	if ref.planResolved() {
		if basedSource, baseSHA, published := expectedRuntimeBasePair(st, ref); published {
			return basePairDiffers(rec, basedSource, baseSHA)
		}
		return declaredSourcePairDiffers(rec, ref)
	}
	return deferredRerunBasePairIsStale(st, rec)
}

// deferredRerunBasePairIsStale decides whether a node's persisted base pair is a stale merge-rework
// override when its declared upstream is an Apply-time expression whose resolved pair is absent
// from the archived plan. A merge-rework override points at a merge's own target branch, which can
// never be the source's declared upstream without a DAG cycle; a valid resolved pair matches a
// producing node's published pair or a merge's declared upstream pair.
func deferredRerunBasePairIsStale(st *persistedRunState, rec *nodeStateRecord) bool {
	if st == nil || rec == nil {
		return false
	}
	basedSource := strings.TrimSpace(rec.BasedSource)
	baseSHA := strings.TrimSpace(rec.BaseSHA)
	if basedSource == "" && baseSHA == "" {
		return false
	}
	for _, key := range sortedMapKeys(st.Nodes) {
		other := st.Nodes[key]
		if other == nil || other == rec || other.Kind != "merge" {
			continue
		}
		target := strings.TrimSpace(other.TargetBranch)
		if target == "" || normalizeRefName(basedSource) != normalizeRefName(target) {
			continue
		}
		if mergeConsumesSourceRecord(other, rec) {
			// A downstream merge that consumes rec reworks it onto the merge's own target
			// branch. That pair can never be rec's declared upstream, and it stays stale
			// even after the merge advances and no longer matches the merge's current tip.
			return true
		}
		// The matching merge is an upstream producer, so its current published pair is a
		// legitimate resolved declared upstream and must be preserved.
		if baseSHA != "" && (baseSHA == strings.TrimSpace(other.LatestTargetSHA) ||
			baseSHA == strings.TrimSpace(other.CommitSHA)) {
			return false
		}
		return true
	}
	for _, key := range sortedMapKeys(st.Nodes) {
		other := st.Nodes[key]
		if other == nil || other == rec {
			continue
		}
		publishedBranch := nonEmptyString(other.WorkBranch, other.TargetBranch, other.CandidateBranch)
		publishedSHA := nonEmptyString(other.CommitSHA, other.LatestTargetSHA)
		if publishedBranch != "" && publishedSHA != "" &&
			normalizeRefName(basedSource) == normalizeRefName(publishedBranch) &&
			baseSHA == publishedSHA {
			return false
		}
		declaredBranch := strings.TrimSpace(other.BasedSource)
		declaredSHA := strings.TrimSpace(other.BaseSHA)
		if declaredBranch != "" && declaredSHA != "" &&
			normalizeRefName(basedSource) == normalizeRefName(declaredBranch) &&
			baseSHA == declaredSHA {
			return false
		}
	}
	return true
}

// mergeConsumesSourceRecord reports whether a merge node consumes rec as one of its sources or
// dependencies. A downstream merge reworks a source onto its own target branch; an upstream merge
// that produces rec's declared base never consumes rec.
func mergeConsumesSourceRecord(mergeRec, sourceRec *nodeStateRecord) bool {
	if mergeRec == nil || sourceRec == nil {
		return false
	}
	for _, candidate := range []string{
		sourceRec.CanonicalAddress,
		sourceRec.Address,
		sourceRec.ParentDynamicAddr,
	} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && slices.Contains(mergeRec.DependsOn, candidate) {
			return true
		}
	}
	if len(mergeRec.DependsOn) > 0 || strings.TrimSpace(sourceRec.WorkBranch) == "" {
		return false
	}
	normalized := normalizeRefName(sourceRec.WorkBranch)
	for _, expected := range mergeRec.ExpectedSources {
		if normalizeRefName(expected) == normalized {
			return true
		}
	}
	return false
}

func basePairDiffers(rec *nodeStateRecord, basedSource, baseSHA string) bool {
	recSource := strings.TrimSpace(rec.BasedSource)
	recSHA := strings.TrimSpace(rec.BaseSHA)
	if recSource != "" && basedSource != "" && recSource != basedSource {
		return true
	}
	return recSHA != "" && baseSHA != "" && recSHA != baseSHA
}

func declaredSourcePairDiffers(rec *nodeStateRecord, ref declaredUpstreamRef) bool {
	baseSHA := strings.TrimSpace(rec.BaseSHA)
	if ref.sha != "" && baseSHA != "" && baseSHA != ref.sha {
		return true
	}
	basedSource := strings.TrimSpace(rec.BasedSource)
	if basedSource == "" {
		return false
	}
	if ref.kind == "worker" || ref.kind == "merge" || ref.kind == "serialized_worker" {
		return false
	}
	if ref.ref == "" && ref.address == "" && ref.sha == "" {
		return false
	}
	return !matchesDeclaredRef(basedSource, ref)
}

func matchesDeclaredRef(basedSource string, ref declaredUpstreamRef) bool {
	normalized := normalizeRefName(basedSource)
	for _, candidate := range []string{ref.ref, ref.address, ref.sha} {
		candidate = normalizeRefName(candidate)
		if candidate != "" && normalized == candidate {
			return true
		}
	}
	return false
}

func normalizeRefName(value string) string {
	return strings.TrimPrefix(strings.TrimSpace(value), "refs/heads/")
}
