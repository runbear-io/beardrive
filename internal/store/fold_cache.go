package store

import "maps"

func cloneFoldResult(r FoldResult) FoldResult {
	r.Target = maps.Clone(r.Target)
	return r
}
