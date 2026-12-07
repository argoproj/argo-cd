package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	argov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	argodiff "github.com/argoproj/argo-cd/v3/util/argo/diff"
)

const (
	// maxArrayMergeElements caps linear array sizes well above any realistic Kubernetes CR
	// while keeping allocation size arithmetic safely bounded against integer overflow.
	maxArrayMergeElements = 1 << 20
	// maxArrayMergeCells caps 2D DP/LCS table cell counts (~8-9 MiB max per table).
	maxArrayMergeCells = 1 << 20
	// maxSimilarityCandidates caps scored (live, desired) pairs retained during Pass 2
	// similarity matching (~8 MiB max for candidate records on 64-bit Go).
	maxSimilarityCandidates = 1 << 18
)

type arrayMergeLimits struct {
	maxElements             int
	maxCells                int
	maxSimilarityCandidates int
}

var defaultArrayMergeLimits = arrayMergeLimits{
	maxElements:             maxArrayMergeElements,
	maxCells:                maxArrayMergeCells,
	maxSimilarityCandidates: maxSimilarityCandidates,
}

type jsonPathStep struct {
	key     string
	index   int
	isIndex bool
}

type jsonPath []jsonPathStep

type mergeState struct {
	limits              arrayMergeLimits
	desiredOnlyStripped []jsonPath
}

func appendPathKey(p jsonPath, key string) jsonPath {
	out := make(jsonPath, len(p)+1)
	copy(out, p)
	out[len(p)] = jsonPathStep{key: key}
	return out
}

func appendPathIndex(p jsonPath, index int) jsonPath {
	out := make(jsonPath, len(p)+1)
	copy(out, p)
	out[len(p)] = jsonPathStep{index: index, isIndex: true}
	return out
}

// ignoreDiffNormContext captures the pre- and post-normalization unstructured representations
// produced by argodiff.Normalize so CreateOrUpdate can reconstruct a complete patched Application
// without losing ignored fields inside JSON arrays.
type ignoreDiffNormContext struct {
	live            *unstructured.Unstructured
	strippedLive    *unstructured.Unstructured
	desired         *unstructured.Unstructured
	strippedDesired *unstructured.Unstructured
}

// buildMergedApplication merges non-ignored changes from desired onto live while preserving
// ignored fields from live (and keeping desired's fields on newly added array elements).
func buildMergedApplication(originalLive, desired *argov1alpha1.Application, diffConfig argodiff.DiffConfig, normCtx *ignoreDiffNormContext) (*argov1alpha1.Application, error) {
	return buildMergedApplicationWithLimits(originalLive, desired, diffConfig, normCtx, defaultArrayMergeLimits)
}

func buildMergedApplicationWithLimits(originalLive, desired *argov1alpha1.Application, diffConfig argodiff.DiffConfig, normCtx *ignoreDiffNormContext, limits arrayMergeLimits) (*argov1alpha1.Application, error) {
	liveMap, err := toJSONMap(normCtx.live.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to convert live application to json map: %w", err)
	}
	strippedLiveMap, err := toJSONMap(normCtx.strippedLive.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to convert normalized live application to json map: %w", err)
	}
	desiredMap, err := toJSONMap(normCtx.desired.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to convert desired application to json map: %w", err)
	}
	strippedDesiredMap, err := toJSONMap(normCtx.strippedDesired.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to convert normalized desired application to json map: %w", err)
	}

	state := &mergeState{limits: limits}
	mergedMap, err := mergeObject(liveMap, strippedLiveMap, desiredMap, strippedDesiredMap, state, nil)
	if err != nil {
		return nil, err
	}

	mergedApp, err := finalizeMergedApplication(mergedMap, originalLive, desired)
	if err != nil {
		return nil, err
	}

	if len(state.desiredOnlyStripped) > 0 && diffConfig != nil {
		mergedApp, err = pruneUnsatisfiedDesiredOnlyStripped(mergedMap, mergedApp, originalLive, desired, diffConfig, normCtx, state)
		if err != nil {
			return nil, err
		}
	}

	return mergedApp, nil
}

func finalizeMergedApplication(mergedMap map[string]any, originalLive, desired *argov1alpha1.Application) (*argov1alpha1.Application, error) {
	mergedBytes, err := json.Marshal(mergedMap)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal merged application: %w", err)
	}

	mergedApp := &argov1alpha1.Application{}
	if err := json.Unmarshal(mergedBytes, mergedApp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal merged application: %w", err)
	}

	// Prohibit ignore rules or JSON round-trips from mutating protected identity/server fields.
	mergedApp.TypeMeta = desired.TypeMeta
	mergedApp.Name = desired.Name
	mergedApp.Namespace = desired.Namespace
	mergedApp.Operation = desired.Operation
	mergedApp.Status = desired.Status
	mergedApp.ResourceVersion = originalLive.ResourceVersion
	mergedApp.UID = originalLive.UID
	mergedApp.CreationTimestamp = originalLive.CreationTimestamp
	mergedApp.DeletionTimestamp = originalLive.DeletionTimestamp
	mergedApp.DeletionGracePeriodSeconds = originalLive.DeletionGracePeriodSeconds
	mergedApp.Generation = originalLive.Generation
	mergedApp.ManagedFields = originalLive.ManagedFields

	// Collapse empty parent structs left behind when desired introduces a parent object (such as
	// spec.syncPolicy or spec.source.kustomize) whose only populated fields are ignored and absent
	// in live, matching the normalization applied in applyIgnoreDifferences.
	mergedApp.Spec = *argo.NormalizeApplicationSpec(&mergedApp.Spec)

	return mergedApp, nil
}

// pruneUnsatisfiedDesiredOnlyStripped validates any field tentatively restored from desired when
// a conditional ignore rule stripped it only from desired. If another ignored field's preserved live
// value prevents the merged object from satisfying that ignore selector, keeping the desired value
// would leave the field visible on live while stripped on desired, causing an infinite patch loop.
// In that case we drop the field to retain the stripped desired result.
func pruneUnsatisfiedDesiredOnlyStripped(
	mergedMap map[string]any,
	mergedApp, originalLive, desired *argov1alpha1.Application,
	diffConfig argodiff.DiffConfig,
	normCtx *ignoreDiffNormContext,
	state *mergeState,
) (*argov1alpha1.Application, error) {
	pending := state.desiredOnlyStripped
	for len(pending) > 0 {
		candApp := mergedApp.DeepCopy()
		candApp.SetGroupVersionKind(argov1alpha1.ApplicationSchemaGroupVersionKind)
		unstructuredCand, err := appToUnstructured(candApp)
		if err != nil {
			return nil, fmt.Errorf("failed to convert merged application to unstructured: %w", err)
		}
		normRes, err := argodiff.Normalize([]*unstructured.Unstructured{unstructuredCand}, []*unstructured.Unstructured{normCtx.desired}, diffConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to normalize merged application: %w", err)
		}
		if len(normRes.Lives) != 1 {
			return nil, fmt.Errorf("expected 1 normalized merged application, got %d", len(normRes.Lives))
		}
		candMap, err := toJSONMap(unstructuredCand.Object)
		if err != nil {
			return nil, fmt.Errorf("failed to convert merged application to json map: %w", err)
		}
		strippedCandMap, err := toJSONMap(normRes.Lives[0].Object)
		if err != nil {
			return nil, fmt.Errorf("failed to convert normalized merged application to json map: %w", err)
		}

		removedAny := false
		var nextPending []jsonPath
		for _, p := range pending {
			survived, err := pathSurvivedNormalization(candMap, strippedCandMap, p, state.limits)
			if err != nil {
				return nil, err
			}
			if survived {
				if deletePathAndEmptyAncestors(mergedMap, p) {
					removedAny = true
				}
			} else {
				nextPending = append(nextPending, p)
			}
		}
		if !removedAny {
			break
		}
		mergedApp, err = finalizeMergedApplication(mergedMap, originalLive, desired)
		if err != nil {
			return nil, err
		}
		pending = nextPending
	}
	return mergedApp, nil
}

// pathSurvivedNormalization reports whether the key at path p in candMap is still present in
// strippedCandMap after normalization (i.e. was NOT stripped by the ignore rules).
func pathSurvivedNormalization(candMap, strippedCandMap map[string]any, p jsonPath, limits arrayMergeLimits) (bool, error) {
	if len(p) == 0 || p[len(p)-1].isIndex {
		return false, nil
	}
	var candCur any = candMap
	var stripCur any = strippedCandMap
	for i := range len(p) - 1 {
		step := p[i]
		if step.isIndex {
			cSlice, cOk := candCur.([]any)
			sSlice, sOk := stripCur.([]any)
			if !cOk || !sOk || step.index < 0 || step.index >= len(cSlice) {
				return false, nil
			}
			matchIdx, err := alignOriginalToStripped(cSlice, sSlice, limits)
			if err != nil {
				return false, err
			}
			sIdx := -1
			for j, origIdx := range matchIdx {
				if origIdx == step.index {
					sIdx = j
					break
				}
			}
			if sIdx < 0 {
				return false, nil
			}
			candCur = cSlice[step.index]
			stripCur = sSlice[sIdx]
		} else {
			cMap, cOk := candCur.(map[string]any)
			sMap, sOk := stripCur.(map[string]any)
			if !cOk || !sOk {
				return false, nil
			}
			cNext, cExists := cMap[step.key]
			sNext, sExists := sMap[step.key]
			if !cExists || !sExists {
				return false, nil
			}
			candCur = cNext
			stripCur = sNext
		}
	}
	sLeaf, ok := stripCur.(map[string]any)
	if !ok {
		return false, nil
	}
	_, exists := sLeaf[p[len(p)-1].key]
	return exists, nil
}

func deletePathAndEmptyAncestors(root map[string]any, p jsonPath) bool {
	if len(p) == 0 || p[len(p)-1].isIndex {
		return false
	}
	type mapParent struct {
		m   map[string]any
		key string
	}
	var cur any = root
	var chain []mapParent
	crossedSlice := false
	for i := range len(p) - 1 {
		step := p[i]
		if step.isIndex {
			slice, ok := cur.([]any)
			if !ok || step.index < 0 || step.index >= len(slice) {
				return false
			}
			cur = slice[step.index]
			chain = nil
			crossedSlice = true
		} else {
			m, ok := cur.(map[string]any)
			if !ok {
				return false
			}
			next, exists := m[step.key]
			if !exists {
				return false
			}
			chain = append(chain, mapParent{m: m, key: step.key})
			cur = next
		}
	}
	leafMap, ok := cur.(map[string]any)
	if !ok {
		return false
	}
	lastKey := p[len(p)-1].key
	if _, exists := leafMap[lastKey]; !exists {
		return false
	}
	delete(leafMap, lastKey)

	minIdx := 1
	if crossedSlice {
		minIdx = 0
	}
	childMap := leafMap
	for i := len(chain) - 1; i >= minIdx; i-- {
		if len(childMap) > 0 {
			break
		}
		delete(chain[i].m, chain[i].key)
		childMap = chain[i].m
	}
	return true
}

// pruneStripEmptiedMapsForComparison collapses empty maps created solely by stripping ignored
// descendants (e.g. valuesObject.config becoming {} after config.local is stripped) so they do not
// show up as spurious diffs against an absent key on the other side, while keeping explicitly
// configured empty maps distinct from absent keys.
func pruneStripEmptiedMapsForComparison(liveOrig, liveStripped, desiredOrig, desiredStripped map[string]any) (map[string]any, map[string]any, error) {
	liveOrigMap, err := toJSONMap(liveOrig)
	if err != nil {
		return nil, nil, err
	}
	liveStrippedMap, err := toJSONMap(liveStripped)
	if err != nil {
		return nil, nil, err
	}
	desiredOrigMap, err := toJSONMap(desiredOrig)
	if err != nil {
		return nil, nil, err
	}
	desiredStrippedMap, err := toJSONMap(desiredStripped)
	if err != nil {
		return nil, nil, err
	}
	pruneStripEmptiedPair(liveOrigMap, liveStrippedMap, desiredOrigMap, desiredStrippedMap)
	return liveStrippedMap, desiredStrippedMap, nil
}

func pruneStripEmptiedPair(lo, ls, do, ds any) {
	loMap, loOk := lo.(map[string]any)
	lsMap, lsOk := ls.(map[string]any)
	doMap, doOk := do.(map[string]any)
	dsMap, dsOk := ds.(map[string]any)
	if loOk && lsOk && doOk && dsOk {
		for k := range lsMap {
			if _, inDS := dsMap[k]; inDS {
				pruneStripEmptiedPair(loMap[k], lsMap[k], doMap[k], dsMap[k])
				if isStripEmptiedMap(loMap[k], lsMap[k]) && isStripEmptiedMap(doMap[k], dsMap[k]) {
					delete(lsMap, k)
					delete(dsMap, k)
				}
			} else {
				pruneStripEmptiedSingle(loMap[k], lsMap[k])
				if isStripEmptiedMap(loMap[k], lsMap[k]) {
					delete(lsMap, k)
				}
			}
		}
		for k := range dsMap {
			if _, inLS := lsMap[k]; inLS {
				continue
			}
			pruneStripEmptiedSingle(doMap[k], dsMap[k])
			if isStripEmptiedMap(doMap[k], dsMap[k]) {
				delete(dsMap, k)
			}
		}
		return
	}

	if loOk && lsOk {
		pruneStripEmptiedSingle(lo, ls)
	}
	if doOk && dsOk {
		pruneStripEmptiedSingle(do, ds)
	}

	loSlice, loSOk := lo.([]any)
	lsSlice, lsSOk := ls.([]any)
	doSlice, doSOk := do.([]any)
	dsSlice, dsSOk := ds.([]any)
	if loSOk && lsSOk && doSOk && dsSOk && len(lsSlice) == len(dsSlice) && sliceHasContainer(lsSlice) && sliceHasContainer(dsSlice) {
		lIdx, lErr := alignOriginalToStripped(loSlice, lsSlice, defaultArrayMergeLimits)
		dIdx, dErr := alignOriginalToStripped(doSlice, dsSlice, defaultArrayMergeLimits)
		if lErr == nil && dErr == nil {
			for i := range lsSlice {
				pruneStripEmptiedPair(loSlice[lIdx[i]], lsSlice[i], doSlice[dIdx[i]], dsSlice[i])
			}
		}
	}
}

func pruneStripEmptiedSingle(o, s any) {
	if oMap, oOk := o.(map[string]any); oOk {
		sMap, sOk := s.(map[string]any)
		if !sOk {
			return
		}
		for k, sv := range sMap {
			ov, exists := oMap[k]
			if !exists {
				continue
			}
			pruneStripEmptiedSingle(ov, sv)
			if isStripEmptiedMap(ov, sv) {
				delete(sMap, k)
			}
		}
		return
	}
	if oSlice, oOk := o.([]any); oOk {
		sSlice, sOk := s.([]any)
		if !sOk || !sliceHasContainer(sSlice) {
			return
		}
		idx, err := alignOriginalToStripped(oSlice, sSlice, defaultArrayMergeLimits)
		if err != nil {
			return
		}
		for i := range sSlice {
			pruneStripEmptiedSingle(oSlice[idx[i]], sSlice[i])
		}
	}
}

func isStripEmptiedMap(orig, stripped any) bool {
	oMap, oOk := orig.(map[string]any)
	sMap, sOk := stripped.(map[string]any)
	return oOk && sOk && len(oMap) > 0 && len(sMap) == 0
}

func sliceHasContainer(s []any) bool {
	for _, v := range s {
		switch v.(type) {
		case map[string]any, []any:
			return true
		}
	}
	return false
}

// toJSONMap normalizes an unstructured map through encoding/json with UseNumber so all four
// trees share identical Go value types (map[string]any, []any, json.Number, string, bool, nil).
func toJSONMap(obj map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func mergeValue(live, liveStripped, desired, desiredStripped any, state *mergeState, path jsonPath) (any, error) {
	// Fast path: if no ignore rule touched either side of this subtree, desired wins outright.
	if jsonValuesEqual(live, liveStripped) && jsonValuesEqual(desired, desiredStripped) {
		return deepCopyJSON(desired), nil
	}

	if dMap, ok := desired.(map[string]any); ok {
		dsMap, dsOk := desiredStripped.(map[string]any)
		if !dsOk {
			return deepCopyJSON(desired), nil
		}
		lMap, lOk := live.(map[string]any)
		lsMap, lsOk := liveStripped.(map[string]any)
		if lOk && lsOk {
			return mergeObject(lMap, lsMap, dMap, dsMap, state, path)
		}
		return mergeObject(nil, nil, dMap, dsMap, state, path)
	}

	if dSlice, ok := desired.([]any); ok {
		dsSlice, dsOk := desiredStripped.([]any)
		if !dsOk {
			return deepCopyJSON(desired), nil
		}
		lSlice, lOk := live.([]any)
		lsSlice, lsOk := liveStripped.([]any)
		if lOk && lsOk {
			return mergeArray(lSlice, lsSlice, dSlice, dsSlice, state, path)
		}
		return mergeArray(nil, nil, dSlice, dsSlice, state, path)
	}

	if desired == nil && live != nil {
		ignored, ok, err := extractIgnored(live, liveStripped, state.limits)
		if err != nil {
			return nil, err
		}
		if ok {
			return ignored, nil
		}
	}

	return deepCopyJSON(desired), nil
}

func mergeObject(live, liveStripped, desired, desiredStripped map[string]any, state *mergeState, path jsonPath) (map[string]any, error) {
	result := make(map[string]any, len(desired))

	// Process all keys present in desired.
	for k, dVal := range desired {
		dsVal, inDesiredStripped := desiredStripped[k]
		lVal, inLive := live[k]
		lsVal, inLiveStripped := liveStripped[k]

		switch {
		case inLive && !inLiveStripped && !inDesiredStripped:
			// Key exists in both and was stripped as ignored from both sides: preserve live's value.
			result[k] = deepCopyJSON(lVal)
		case inLive && inLiveStripped && inDesiredStripped:
			// Key survived on both sides; recurse to preserve any ignored descendants.
			mergedVal, err := mergeValue(lVal, lsVal, dVal, dsVal, state, appendPathKey(path, k))
			if err != nil {
				return nil, err
			}
			result[k] = mergedVal
		case inLive && !inLiveStripped && inDesiredStripped:
			// Key was stripped only from live (e.g. conditional jq matched live, not desired):
			// apply desired so subsequent reconciles converge instead of looping.
			result[k] = deepCopyJSON(dVal)
		case inLive && inLiveStripped && !inDesiredStripped:
			// Key was stripped only from desired (e.g. conditional jq matched desired, not live):
			// tentatively apply desired and validate against the ignore selector on the merged object
			// so we keep it only when doing so makes the merged object satisfy the selector.
			result[k] = deepCopyJSON(dVal)
			state.desiredOnlyStripped = append(state.desiredOnlyStripped, appendPathKey(path, k))
		case !inLive && !inDesiredStripped:
			// Key is desired-only and stripped as ignored (e.g. spec.syncPolicy.automated absent in live):
			// omit to preserve live's absence of the ignored field.
		default:
			// Key is desired-only and survived normalization: recurse with nil live so nested
			// ignored object fields remain omitted while brand-new array elements keep their fields.
			mergedVal, err := mergeValue(nil, nil, dVal, dsVal, state, appendPathKey(path, k))
			if err != nil {
				return nil, err
			}
			if isStripEmptiedMap(dVal, mergedVal) {
				continue
			}
			result[k] = mergedVal
		}
	}

	// Process keys present only in live.
	for k, lVal := range live {
		if _, inDesired := desired[k]; inDesired {
			continue
		}
		lsVal, inLiveStripped := liveStripped[k]
		if !inLiveStripped {
			// Entire key was stripped as ignored from live: preserve live's value.
			result[k] = deepCopyJSON(lVal)
			continue
		}
		// Desired deleted this key, but it may still contain ignored descendants (e.g. kustomize.images).
		ignored, ok, err := extractIgnored(lVal, lsVal, state.limits)
		if err != nil {
			return nil, err
		}
		if ok {
			result[k] = ignored
		}
	}

	return result, nil
}

// mergeArray reconciles an array across (liveOrig, liveStripped, desiredOrig, desiredStripped):
//  1. Separate each side into surviving elements and whole-element ignored items.
//  2. Align surviving live and desired elements (exact matches first, unique-target inline Kustomize
//     patches, then map similarity).
//  3. Merge matched pairs recursively, keep full desired elements for brand-new entries, and
//     re-insert any whole-element ignored live items near their original neighbors.
func mergeArray(liveOrig, liveStripped, desiredOrig, desiredStripped []any, state *mergeState, path jsonPath) ([]any, error) {
	if len(liveOrig) > maxArrayMergeElements || len(liveOrig) > state.limits.maxElements ||
		len(liveStripped) > maxArrayMergeElements || len(liveStripped) > state.limits.maxElements ||
		len(desiredOrig) > maxArrayMergeElements || len(desiredOrig) > state.limits.maxElements ||
		len(desiredStripped) > maxArrayMergeElements || len(desiredStripped) > state.limits.maxElements {
		return nil, fmt.Errorf("array merge element limit exceeded (live=%d, desired=%d)", len(liveOrig), len(desiredOrig))
	}

	liveMatchIdx, err := alignOriginalToStripped(liveOrig, liveStripped, state.limits)
	if err != nil {
		return nil, err
	}
	desiredMatchIdx, err := alignOriginalToStripped(desiredOrig, desiredStripped, state.limits)
	if err != nil {
		return nil, err
	}

	// Collect indices of live elements removed as whole elements by ignore rules.
	liveSurvSet := make([]bool, len(liveOrig))
	for _, idx := range liveMatchIdx {
		liveSurvSet[idx] = true
	}
	var liveIgnoredOrigIdx []int
	for i := range liveOrig {
		if !liveSurvSet[i] {
			liveIgnoredOrigIdx = append(liveIgnoredOrigIdx, i)
		}
	}

	matchedLive, err := alignSurvivingElements(liveStripped, desiredStripped, state.limits)
	if err != nil {
		return nil, err
	}

	survCount := len(desiredStripped)
	if survCount > maxArrayMergeElements {
		return nil, fmt.Errorf("array merge element limit exceeded (surviving=%d)", survCount)
	}

	// Precompute re-insertion slots for whole-element ignored live items so recursive merges know
	// each surviving element's final index in the merged slice.
	var slots [][]any
	if len(liveIgnoredOrigIdx) > 0 {
		origLiveToMergedPos := make(map[int]int, survCount)
		for j, liveSurvIdx := range matchedLive {
			if liveSurvIdx >= 0 {
				origLiveToMergedPos[liveMatchIdx[liveSurvIdx]] = j
			}
		}

		slots = make([][]any, survCount+1)
		for _, origIdx := range liveIgnoredOrigIdx {
			inserted := false
			for p := origIdx - 1; p >= 0; p-- {
				if pos, ok := origLiveToMergedPos[p]; ok {
					slots[pos+1] = append(slots[pos+1], deepCopyJSON(liveOrig[origIdx]))
					inserted = true
					break
				}
			}
			if !inserted {
				for q := origIdx + 1; q < len(liveOrig); q++ {
					if pos, ok := origLiveToMergedPos[q]; ok {
						slots[pos] = append(slots[pos], deepCopyJSON(liveOrig[origIdx]))
						inserted = true
						break
					}
				}
			}
			if !inserted {
				slots[survCount] = append(slots[survCount], deepCopyJSON(liveOrig[origIdx]))
			}
		}
	}

	mergedSurv := make([]any, survCount)
	finalIdx := 0
	for j := range desiredStripped {
		if slots != nil {
			finalIdx += len(slots[j])
		}
		dOrig := desiredOrig[desiredMatchIdx[j]]
		liveSurvIdx := matchedLive[j]
		if liveSurvIdx < 0 {
			// Brand-new desired array element: keep all of its fields (including ignored ones)
			// so newly added entries are initialized completely (e.g. targetRevision on a new source).
			mergedSurv[j] = deepCopyJSON(dOrig)
		} else {
			lOrig := liveOrig[liveMatchIdx[liveSurvIdx]]
			mergedItem, err := mergeValue(lOrig, liveStripped[liveSurvIdx], dOrig, desiredStripped[j], state, appendPathIndex(path, finalIdx))
			if err != nil {
				return nil, err
			}
			mergedSurv[j] = mergedItem
		}
		finalIdx++
	}

	if slots == nil {
		return mergedSurv, nil
	}

	result := make([]any, 0, survCount)
	for j := range mergedSurv {
		result = append(result, slots[j]...)
		result = append(result, mergedSurv[j])
	}
	result = append(result, slots[survCount]...)
	return result, nil
}

// alignOriginalToStripped maps each element of stripped to its original index in orig.
// Because argodiff.Normalize only deletes keys/elements and never reorders, stripped is an
// order-preserving subsequence of field-stripped elements from orig.
func alignOriginalToStripped(orig, stripped []any, limits arrayMergeLimits) ([]int, error) {
	n, k := len(orig), len(stripped)
	if n > maxArrayMergeElements || n > limits.maxElements || k > maxArrayMergeElements || k > limits.maxElements {
		return nil, fmt.Errorf("array alignment element limit exceeded (orig=%d, stripped=%d)", n, k)
	}
	if k == 0 {
		return nil, nil
	}
	if k > n {
		return nil, fmt.Errorf("cannot align stripped array (%d elements) to shorter original array (%d elements)", k, n)
	}
	if k == n {
		idx := make([]int, k)
		for i := range idx {
			idx[i] = i
		}
		return idx, nil
	}

	// Banded DP over the deletion slack d = n - k maximizing exact matches across valid alignments.
	d := n - k
	if k > maxArrayMergeCells || k > limits.maxCells ||
		d > maxArrayMergeCells || d > limits.maxCells ||
		(k+1) > maxArrayMergeCells/(d+1) || (k+1) > limits.maxCells/(d+1) {
		return nil, fmt.Errorf("array alignment DP budget exceeded for %d original and %d stripped elements", n, k)
	}

	dp := make([][]int, k+1)
	take := make([][]bool, k+1)
	for j := range k + 1 {
		dp[j] = make([]int, d+1)
		take[j] = make([]bool, d+1)
		if j > 0 {
			for offset := range d + 1 {
				dp[j][offset] = -1
			}
		}
	}

	for j := 1; j <= k; j++ {
		for offset := range d + 1 {
			best := -1
			if offset > 0 {
				best = dp[j][offset-1]
			}
			origElem := orig[j+offset-1]
			if dp[j-1][offset] >= 0 && isStrippedVersionOf(origElem, stripped[j-1]) {
				cand := dp[j-1][offset]
				if jsonValuesEqualWithTolerance(origElem, stripped[j-1], true) {
					cand++
				}
				if best < 0 || cand > best {
					best = cand
					take[j][offset] = true
				}
			}
			dp[j][offset] = best
		}
	}

	if dp[k][d] < 0 {
		return nil, fmt.Errorf("failed to align stripped array (%d elements) to original array (%d elements)", k, n)
	}

	matchIdx := make([]int, k)
	j, offset := k, d
	for j > 0 {
		if take[j][offset] {
			matchIdx[j-1] = j + offset - 1
			j--
		} else {
			offset--
		}
	}
	return matchIdx, nil
}

// alignSurvivingElements matches each element in desiredStripped to at most one element in
// liveStripped, returning -1 for unmatched (newly added) desired elements.
func alignSurvivingElements(liveStripped, desiredStripped []any, limits arrayMergeLimits) ([]int, error) {
	m, n := len(liveStripped), len(desiredStripped)
	if m > maxArrayMergeElements || m > limits.maxElements || n > maxArrayMergeElements || n > limits.maxElements {
		return nil, fmt.Errorf("array merge element limit exceeded (live=%d, desired=%d)", m, n)
	}
	matchedLive := make([]int, n)
	for j := range matchedLive {
		matchedLive[j] = -1
	}
	if m == 0 || n == 0 {
		return matchedLive, nil
	}

	liveUsed := make([]bool, m)

	// Pass 1a: order-preserving exact matches via prefix/suffix trimming + bounded LCS on the middle.
	prefix := 0
	for prefix < m && prefix < n && jsonValuesEqual(liveStripped[prefix], desiredStripped[prefix]) {
		matchedLive[prefix] = prefix
		liveUsed[prefix] = true
		prefix++
	}
	suffix := 0
	for suffix < m-prefix && suffix < n-prefix && jsonValuesEqual(liveStripped[m-1-suffix], desiredStripped[n-1-suffix]) {
		li := m - 1 - suffix
		dj := n - 1 - suffix
		matchedLive[dj] = li
		liveUsed[li] = true
		suffix++
	}

	remM := m - prefix - suffix
	remN := n - prefix - suffix
	if remM > 0 && remN > 0 {
		if remM > maxArrayMergeCells || remM > limits.maxCells ||
			remN > maxArrayMergeCells || remN > limits.maxCells ||
			(remM+1) > maxArrayMergeCells/(remN+1) || (remM+1) > limits.maxCells/(remN+1) {
			return nil, fmt.Errorf("array merge LCS budget exceeded for %d live and %d desired unmatched elements", remM, remN)
		}
		lcs := make([][]int, remM+1)
		for i := range lcs {
			lcs[i] = make([]int, remN+1)
		}
		for i := remM - 1; i >= 0; i-- {
			for j := remN - 1; j >= 0; j-- {
				switch {
				case jsonValuesEqual(liveStripped[prefix+i], desiredStripped[prefix+j]):
					lcs[i][j] = lcs[i+1][j+1] + 1
				case lcs[i+1][j] >= lcs[i][j+1]:
					lcs[i][j] = lcs[i+1][j]
				default:
					lcs[i][j] = lcs[i][j+1]
				}
			}
		}
		for i, j := 0, 0; i < remM && j < remN; {
			switch {
			case jsonValuesEqual(liveStripped[prefix+i], desiredStripped[prefix+j]):
				matchedLive[prefix+j] = prefix + i
				liveUsed[prefix+i] = true
				i++
				j++
			case lcs[i+1][j] >= lcs[i][j+1]:
				i++
			default:
				j++
			}
		}
	}

	// Pass 1b: remaining exact matches (e.g. reordered identical elements).
	for j := range n {
		if matchedLive[j] >= 0 {
			continue
		}
		for i := range m {
			if liveUsed[i] {
				continue
			}
			if jsonValuesEqual(liveStripped[i], desiredStripped[j]) {
				matchedLive[j] = i
				liveUsed[i] = true
				break
			}
		}
	}

	// Pass 1c: match inline Kustomize patches by exact target when that target is unique on both
	// sides (e.g. when patch is ignored and only options changed, leaving no top-level scalar keys).
	matchUniqueInlineKustomizePatches(liveStripped, desiredStripped, liveUsed, matchedLive)

	// Pass 2: bounded similarity matching for modified object elements (map[string]any).
	maxCandidates := min(limits.maxSimilarityCandidates, maxSimilarityCandidates)
	type candidate struct {
		liveIdx    int
		desiredIdx int
		score      int
		dist       int
	}
	var candidates []candidate
	for i := range m {
		if liveUsed[i] {
			continue
		}
		lMap, lOk := liveStripped[i].(map[string]any)
		if !lOk {
			continue
		}
		for j := range n {
			if matchedLive[j] >= 0 {
				continue
			}
			dMap, dOk := desiredStripped[j].(map[string]any)
			if !dOk {
				continue
			}
			score := mapSimilarityScore(lMap, dMap)
			if score > 0 {
				if len(candidates) >= maxCandidates {
					return nil, fmt.Errorf("array merge similarity candidate limit (%d) exceeded for %d live and %d desired elements", maxCandidates, m, n)
				}
				dist := i - j
				if dist < 0 {
					dist = -dist
				}
				candidates = append(candidates, candidate{
					liveIdx:    i,
					desiredIdx: j,
					score:      score,
					dist:       dist,
				})
			}
		}
	}

	sort.Slice(candidates, func(a, b int) bool {
		if candidates[a].score != candidates[b].score {
			return candidates[a].score > candidates[b].score
		}
		if candidates[a].dist != candidates[b].dist {
			return candidates[a].dist < candidates[b].dist
		}
		if candidates[a].liveIdx != candidates[b].liveIdx {
			return candidates[a].liveIdx < candidates[b].liveIdx
		}
		return candidates[a].desiredIdx < candidates[b].desiredIdx
	})

	for _, c := range candidates {
		if liveUsed[c.liveIdx] || matchedLive[c.desiredIdx] >= 0 {
			continue
		}
		matchedLive[c.desiredIdx] = c.liveIdx
		liveUsed[c.liveIdx] = true
	}

	return matchedLive, nil
}

var kustomizeSelectorKeys = map[string]struct{}{
	"group":              {},
	"version":            {},
	"kind":               {},
	"name":               {},
	"namespace":          {},
	"annotationSelector": {},
	"labelSelector":      {},
}

// inlineKustomizePatchTargetKey returns a canonical JSON key for "target" when m matches the shape
// of a stripped inline KustomizePatch (no "path", only KustomizePatch keys, and a non-empty valid
// KustomizeSelector map under "target").
func inlineKustomizePatchTargetKey(m map[string]any) (string, bool) {
	if len(m) == 0 {
		return "", false
	}
	for k := range m {
		if k != "target" && k != "options" && k != "patch" {
			return "", false
		}
	}
	target, ok := m["target"].(map[string]any)
	if !ok || len(target) == 0 {
		return "", false
	}
	hasNonEmpty := false
	for tk, tv := range target {
		if _, allowed := kustomizeSelectorKeys[tk]; !allowed {
			return "", false
		}
		s, ok := tv.(string)
		if !ok {
			return "", false
		}
		if s != "" {
			hasNonEmpty = true
		}
	}
	if !hasNonEmpty {
		return "", false
	}
	raw, err := json.Marshal(target)
	if err != nil {
		return "", false
	}
	return string(raw), true
}

func matchUniqueInlineKustomizePatches(liveStripped, desiredStripped []any, liveUsed []bool, matchedLive []int) {
	liveTargetCounts := make(map[string]int)
	liveTargetKeys := make([]string, len(liveStripped))
	hasAnyLiveTarget := false
	for i, item := range liveStripped {
		if lMap, ok := item.(map[string]any); ok {
			if key, ok := inlineKustomizePatchTargetKey(lMap); ok {
				liveTargetKeys[i] = key
				liveTargetCounts[key]++
				hasAnyLiveTarget = true
			}
		}
	}
	if !hasAnyLiveTarget {
		return
	}

	desiredTargetCounts := make(map[string]int)
	desiredTargetKeys := make([]string, len(desiredStripped))
	for j, item := range desiredStripped {
		if dMap, ok := item.(map[string]any); ok {
			if key, ok := inlineKustomizePatchTargetKey(dMap); ok {
				desiredTargetKeys[j] = key
				desiredTargetCounts[key]++
			}
		}
	}

	uniqueLiveByTarget := make(map[string]int)
	for i, key := range liveTargetKeys {
		if key == "" || liveUsed[i] {
			continue
		}
		if liveTargetCounts[key] == 1 && desiredTargetCounts[key] == 1 {
			uniqueLiveByTarget[key] = i
		}
	}
	if len(uniqueLiveByTarget) == 0 {
		return
	}

	for j, key := range desiredTargetKeys {
		if key == "" || matchedLive[j] >= 0 {
			continue
		}
		if li, ok := uniqueLiveByTarget[key]; ok && !liveUsed[li] {
			matchedLive[j] = li
			liveUsed[li] = true
		}
	}
}

// identityKeys are top-level fields that distinguish separate array elements when an explicit
// matching "name" is not present (for example, unnamed spec.sources[] entries or keyed maps).
var identityKeys = []string{"chart", "ref", "path", "repoURL", "id", "uid", "key"}

// mapSimilarityScore scores how likely two stripped JSON objects represent the same array element.
//
// Objects with distinct non-empty "name" fields are always treated as distinct entities (score 0).
// When objects do not share an explicit non-empty "name", conflicting identity fields or mismatched
// source kinds disqualify matching so ignored fields are never copied onto a replacement element.
// At least one top-level scalar field must match; nested sub-objects only break ties.
func mapSimilarityScore(a, b map[string]any) int {
	aName, aHasName := nonEmptyString(a["name"])
	bName, bHasName := nonEmptyString(b["name"])
	if aHasName && bHasName && aName != bName {
		return 0
	}
	sameExplicitName := aHasName && bHasName && aName == bName

	if !sameExplicitName && hasIdentityConflict(a, b) {
		return 0
	}

	topLevelScalarScore := 0
	nestedScore := 0
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			continue
		}
		if jsonValuesEqual(av, bv) {
			switch v := av.(type) {
			case string:
				if v != "" {
					if k == "name" {
						topLevelScalarScore += 100
					} else {
						topLevelScalarScore += 10
					}
				}
			case json.Number:
				topLevelScalarScore += 10
			case map[string]any:
				if len(v) > 0 {
					nestedScore += 5
				}
			case []any:
				if len(v) > 0 {
					nestedScore += 5
				}
			}
			continue
		}
		if aSub, aOk := av.(map[string]any); aOk {
			if bSub, bOk := bv.(map[string]any); bOk {
				if subScore := mapSimilarityScore(aSub, bSub); subScore > 0 {
					nested := subScore / 10
					if nested == 0 {
						nested = 1
					}
					nestedScore += nested
				}
			}
		}
	}

	if topLevelScalarScore == 0 {
		return 0
	}
	return topLevelScalarScore + nestedScore
}

func hasIdentityConflict(a, b map[string]any) bool {
	for _, k := range identityKeys {
		av, aHas := nonEmptyString(a[k])
		bv, bHas := nonEmptyString(b[k])
		if aHas && bHas && av != bv {
			return true
		}
	}

	// Switching between a Helm chart source and a non-chart source represents a distinct source.
	_, aHasChart := nonEmptyString(a["chart"])
	_, bHasChart := nonEmptyString(b["chart"])
	if aHasChart != bHasChart {
		return true
	}

	// Switching between a ref-only source and a path-only source represents a distinct source.
	_, aHasPath := nonEmptyString(a["path"])
	_, bHasPath := nonEmptyString(b["path"])
	_, aHasRef := nonEmptyString(a["ref"])
	_, bHasRef := nonEmptyString(b["ref"])
	if (aHasRef && !aHasPath && bHasPath && !bHasRef) || (aHasPath && !aHasRef && bHasRef && !bHasPath) {
		return true
	}

	// Inline Kustomize patches targeting distinct resources represent distinct patches.
	if aTargetKey, aIsPatch := inlineKustomizePatchTargetKey(a); aIsPatch {
		if bTargetKey, bIsPatch := inlineKustomizePatchTargetKey(b); bIsPatch && aTargetKey != bTargetKey {
			return true
		}
	}

	return false
}

func nonEmptyString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && s != ""
}

// extractIgnored extracts only the subset of orig that was removed when producing stripped.
func extractIgnored(orig, stripped any, limits arrayMergeLimits) (any, bool, error) {
	if jsonValuesEqual(orig, stripped) {
		return nil, false, nil
	}

	if oMap, ok := orig.(map[string]any); ok {
		sMap, sOk := stripped.(map[string]any)
		if !sOk {
			return nil, false, nil
		}
		res := make(map[string]any)
		for k, ov := range oMap {
			sv, exists := sMap[k]
			if !exists {
				res[k] = deepCopyJSON(ov)
				continue
			}
			sub, hasIgnored, err := extractIgnored(ov, sv, limits)
			if err != nil {
				return nil, false, err
			}
			if hasIgnored {
				res[k] = sub
			}
		}
		if len(res) == 0 {
			return nil, false, nil
		}
		return res, true, nil
	}

	if oSlice, ok := orig.([]any); ok {
		sSlice, sOk := stripped.([]any)
		if !sOk {
			return nil, false, nil
		}
		matchIdx, err := alignOriginalToStripped(oSlice, sSlice, limits)
		if err != nil {
			return nil, false, err
		}
		if len(matchIdx) == len(oSlice) {
			return nil, false, nil
		}
		surv := make([]bool, len(oSlice))
		for _, idx := range matchIdx {
			surv[idx] = true
		}
		var res []any
		for i, v := range oSlice {
			if !surv[i] {
				res = append(res, deepCopyJSON(v))
			}
		}
		if len(res) == 0 {
			return nil, false, nil
		}
		return res, true, nil
	}

	return nil, false, nil
}

// isStrippedVersionOf reports whether stripped could be obtained from orig solely by deleting
// object keys and/or array elements. Numeric comparisons tolerate float64 round-trip precision
// loss introduced by gojq normalization (jqNormalizerPatch.Apply decodes JSON without UseNumber),
// while the merged output always preserves the untruncated original json.Number.
func isStrippedVersionOf(orig, stripped any) bool {
	if jsonValuesEqualWithTolerance(orig, stripped, true) {
		return true
	}

	if oMap, ok := orig.(map[string]any); ok {
		sMap, sOk := stripped.(map[string]any)
		if !sOk || len(sMap) > len(oMap) {
			return false
		}
		for k, sv := range sMap {
			ov, exists := oMap[k]
			if !exists || !isStrippedVersionOf(ov, sv) {
				return false
			}
		}
		return true
	}

	if oSlice, ok := orig.([]any); ok {
		sSlice, sOk := stripped.([]any)
		if !sOk || len(sSlice) > len(oSlice) {
			return false
		}
		si := 0
		for oi := 0; oi < len(oSlice) && si < len(sSlice); oi++ {
			if isStrippedVersionOf(oSlice[oi], sSlice[si]) {
				si++
			}
		}
		return si == len(sSlice)
	}

	return false
}

func jsonValuesEqual(a, b any) bool {
	return jsonValuesEqualWithTolerance(a, b, false)
}

func jsonValuesEqualWithTolerance(a, b any, tolerateFloat64RoundTrip bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}

	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			bvVal, exists := bv[k]
			if !exists || !jsonValuesEqualWithTolerance(v, bvVal, tolerateFloat64RoundTrip) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonValuesEqualWithTolerance(av[i], bv[i], tolerateFloat64RoundTrip) {
				return false
			}
		}
		return true
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		if jsonNumbersExactEqual(av, bv) {
			return true
		}
		if tolerateFloat64RoundTrip {
			af, aErr := av.Float64()
			bf, bErr := bv.Float64()
			return aErr == nil && bErr == nil && af == bf
		}
		return false
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	default:
		return a == b
	}
}

func jsonNumbersExactEqual(a, b json.Number) bool {
	if a == b {
		return true
	}
	ar, aOk := new(big.Rat).SetString(string(a))
	br, bOk := new(big.Rat).SetString(string(b))
	return aOk && bOk && ar.Cmp(br) == 0
}

func deepCopyJSON(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = deepCopyJSON(val)
		}
		return out
	case []any:
		return deepCopySlice(tv)
	default:
		return v
	}
}

func deepCopySlice(s []any) []any {
	if s == nil {
		return nil
	}
	out := make([]any, len(s))
	for i, val := range s {
		out[i] = deepCopyJSON(val)
	}
	return out
}
