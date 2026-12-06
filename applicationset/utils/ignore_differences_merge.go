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
)

// maxArrayMergeElements caps array-alignment DP tables well above any realistic Kubernetes CR
// while keeping allocation size arithmetic safely bounded against integer overflow.
const maxArrayMergeElements = 1 << 20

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
func buildMergedApplication(originalLive, desired *argov1alpha1.Application, normCtx *ignoreDiffNormContext) (*argov1alpha1.Application, error) {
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

	mergedMap := mergeObject(liveMap, strippedLiveMap, desiredMap, strippedDesiredMap)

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

func mergeValue(live, liveStripped, desired, desiredStripped any) any {
	// Fast path: if no ignore rule touched either side of this subtree, desired wins outright.
	if jsonValuesEqual(live, liveStripped) && jsonValuesEqual(desired, desiredStripped) {
		return deepCopyJSON(desired)
	}

	if dMap, ok := desired.(map[string]any); ok {
		dsMap, dsOk := desiredStripped.(map[string]any)
		if !dsOk {
			return deepCopyJSON(desired)
		}
		lMap, lOk := live.(map[string]any)
		lsMap, lsOk := liveStripped.(map[string]any)
		if lOk && lsOk {
			return mergeObject(lMap, lsMap, dMap, dsMap)
		}
		return mergeObject(nil, nil, dMap, dsMap)
	}

	if dSlice, ok := desired.([]any); ok {
		dsSlice, dsOk := desiredStripped.([]any)
		if !dsOk {
			return deepCopyJSON(desired)
		}
		lSlice, lOk := live.([]any)
		lsSlice, lsOk := liveStripped.([]any)
		if lOk && lsOk {
			return mergeArray(lSlice, lsSlice, dSlice, dsSlice)
		}
		return mergeArray(nil, nil, dSlice, dsSlice)
	}

	if desired == nil && live != nil {
		if ignored, ok := extractIgnored(live, liveStripped); ok {
			return ignored
		}
	}

	return deepCopyJSON(desired)
}

func mergeObject(live, liveStripped, desired, desiredStripped map[string]any) map[string]any {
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
			result[k] = mergeValue(lVal, lsVal, dVal, dsVal)
		case inLive && !inLiveStripped && inDesiredStripped:
			// Key was stripped only from live (e.g. conditional jq matched live, not desired):
			// apply desired so subsequent reconciles converge instead of looping.
			result[k] = deepCopyJSON(dVal)
		case inLive && inLiveStripped && !inDesiredStripped:
			// Key was stripped only from desired (e.g. conditional jq matched desired, not live):
			// apply desired so subsequent reconciles converge without erasing the field.
			result[k] = deepCopyJSON(dVal)
		case !inLive && !inDesiredStripped:
			// Key is desired-only and stripped as ignored (e.g. spec.syncPolicy.automated absent in live):
			// omit to preserve live's absence of the ignored field.
		default:
			// Key is desired-only and survived normalization: recurse with nil live so nested
			// ignored object fields remain omitted while brand-new array elements keep their fields.
			result[k] = mergeValue(nil, nil, dVal, dsVal)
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
		if ignored, ok := extractIgnored(lVal, lsVal); ok {
			result[k] = ignored
		}
	}

	return result
}

// mergeArray reconciles an array across (liveOrig, liveStripped, desiredOrig, desiredStripped):
//  1. Separate each side into surviving elements and whole-element ignored items.
//  2. Align surviving live and desired elements (exact matches first, then map similarity).
//  3. Merge matched pairs recursively, keep full desired elements for brand-new entries, and
//     re-insert any whole-element ignored live items near their original neighbors.
func mergeArray(liveOrig, liveStripped, desiredOrig, desiredStripped []any) []any {
	if len(liveOrig) > maxArrayMergeElements || len(liveStripped) > maxArrayMergeElements ||
		len(desiredOrig) > maxArrayMergeElements || len(desiredStripped) > maxArrayMergeElements {
		return deepCopySlice(desiredOrig)
	}

	liveMatchIdx, liveOK := alignOriginalToStripped(liveOrig, liveStripped)
	desiredMatchIdx, desiredOK := alignOriginalToStripped(desiredOrig, desiredStripped)
	if !liveOK || !desiredOK {
		return deepCopySlice(desiredOrig)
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

	matchedLive := alignSurvivingElements(liveStripped, desiredStripped)

	mergedSurv := make([]any, len(desiredStripped))
	for j := range desiredStripped {
		dOrig := desiredOrig[desiredMatchIdx[j]]
		liveSurvIdx := matchedLive[j]
		if liveSurvIdx < 0 {
			// Brand-new desired array element: keep all of its fields (including ignored ones)
			// so newly added entries are initialized completely (e.g. targetRevision on a new source).
			mergedSurv[j] = deepCopyJSON(dOrig)
		} else {
			lOrig := liveOrig[liveMatchIdx[liveSurvIdx]]
			mergedSurv[j] = mergeValue(lOrig, liveStripped[liveSurvIdx], dOrig, desiredStripped[j])
		}
	}

	if len(liveIgnoredOrigIdx) == 0 {
		return mergedSurv
	}

	// Map each matched original live index to its position in mergedSurv so whole-element
	// ignored live items can be re-inserted next to their original neighbors.
	origLiveToMergedPos := make(map[int]int, len(mergedSurv))
	for j, liveSurvIdx := range matchedLive {
		if liveSurvIdx >= 0 {
			origLiveToMergedPos[liveMatchIdx[liveSurvIdx]] = j
		}
	}

	if len(mergedSurv) > maxArrayMergeElements {
		return deepCopySlice(desiredOrig)
	}
	survCount := len(mergedSurv)

	slots := make([][]any, survCount+1)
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

	result := make([]any, 0, survCount)
	for j := range mergedSurv {
		result = append(result, slots[j]...)
		result = append(result, mergedSurv[j])
	}
	result = append(result, slots[survCount]...)
	return result
}

// alignOriginalToStripped maps each element of stripped to its original index in orig.
// Because argodiff.Normalize only deletes keys/elements and never reorders, stripped is an
// order-preserving subsequence of field-stripped elements from orig.
func alignOriginalToStripped(orig, stripped []any) ([]int, bool) {
	if len(orig) > maxArrayMergeElements || len(stripped) > maxArrayMergeElements {
		return nil, false
	}
	n, k := len(orig), len(stripped)
	if k == 0 {
		return nil, true
	}
	if k > n {
		return nil, false
	}
	if k == n {
		idx := make([]int, k)
		for i := range idx {
			idx[i] = i
		}
		return idx, true
	}

	// DP maximizing the number of exact element matches across valid subsequence alignments.
	dp := make([][]int, n+1)
	take := make([][]bool, n+1)
	for i := 0; i <= n; i++ {
		dp[i] = make([]int, k+1)
		take[i] = make([]bool, k+1)
		for j := 1; j <= k; j++ {
			dp[i][j] = -1
		}
	}

	for i := 1; i <= n; i++ {
		for j := 1; j <= k; j++ {
			best := dp[i-1][j]
			if dp[i-1][j-1] >= 0 && isStrippedVersionOf(orig[i-1], stripped[j-1]) {
				cand := dp[i-1][j-1]
				if jsonValuesEqualWithTolerance(orig[i-1], stripped[j-1], true) {
					cand++
				}
				if best < 0 || cand > best {
					best = cand
					take[i][j] = true
				}
			}
			dp[i][j] = best
		}
	}

	if dp[n][k] < 0 {
		return nil, false
	}

	matchIdx := make([]int, k)
	i, j := n, k
	for j > 0 {
		if take[i][j] {
			matchIdx[j-1] = i - 1
			i--
			j--
		} else {
			i--
		}
	}
	return matchIdx, true
}

// alignSurvivingElements matches each element in desiredStripped to at most one element in
// liveStripped, returning -1 for unmatched (newly added) desired elements.
func alignSurvivingElements(liveStripped, desiredStripped []any) []int {
	m, n := len(liveStripped), len(desiredStripped)
	matchedLive := make([]int, n)
	for j := range matchedLive {
		matchedLive[j] = -1
	}
	if len(liveStripped) > maxArrayMergeElements || len(desiredStripped) > maxArrayMergeElements {
		return matchedLive
	}
	if m == 0 || n == 0 {
		return matchedLive
	}

	liveUsed := make([]bool, m)

	// Pass 1a: order-preserving exact matches via LCS on stripped elements.
	lcs := make([][]int, m+1)
	for i := range lcs {
		lcs[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			switch {
			case jsonValuesEqual(liveStripped[i], desiredStripped[j]):
				lcs[i][j] = lcs[i+1][j+1] + 1
			case lcs[i+1][j] >= lcs[i][j+1]:
				lcs[i][j] = lcs[i+1][j]
			default:
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	for i, j := 0, 0; i < m && j < n; {
		switch {
		case jsonValuesEqual(liveStripped[i], desiredStripped[j]):
			matchedLive[j] = i
			liveUsed[i] = true
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			i++
		default:
			j++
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

	// Pass 2: similarity matching for modified object elements (map[string]any).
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

	return matchedLive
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

	return false
}

func nonEmptyString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && s != ""
}

// extractIgnored extracts only the subset of orig that was removed when producing stripped.
func extractIgnored(orig, stripped any) (any, bool) {
	if jsonValuesEqual(orig, stripped) {
		return nil, false
	}

	if oMap, ok := orig.(map[string]any); ok {
		sMap, sOk := stripped.(map[string]any)
		if !sOk {
			return nil, false
		}
		res := make(map[string]any)
		for k, ov := range oMap {
			sv, exists := sMap[k]
			if !exists {
				res[k] = deepCopyJSON(ov)
				continue
			}
			if sub, hasIgnored := extractIgnored(ov, sv); hasIgnored {
				res[k] = sub
			}
		}
		if len(res) == 0 {
			return nil, false
		}
		return res, true
	}

	if oSlice, ok := orig.([]any); ok {
		sSlice, sOk := stripped.([]any)
		if !sOk {
			return nil, false
		}
		matchIdx, aligned := alignOriginalToStripped(oSlice, sSlice)
		if !aligned || len(matchIdx) == len(oSlice) {
			return nil, false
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
			return nil, false
		}
		return res, true
	}

	return nil, false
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
