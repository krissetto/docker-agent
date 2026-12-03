package fusion

import (
	"cmp"
	"maps"
	"slices"
)

// KeyedResult represents a fused item produced by FuseKeyedRRF.
type KeyedResult[K comparable, T any] struct {
	Key   K
	Item  T
	Score float64
	Ranks map[string]int // 1-based rank in each source that returned this key
}

// FuseKeyedRRF combines ranked lists from multiple named sources using
// Reciprocal Rank Fusion:
//
//	score(key) = sum_source(1 / (k + rank(source, key)))
//
// where rank is 1-based and k defaults to 60 if k <= 0.
// keyFn extracts the deduplication key from each item; the first item seen for
// a given key is preserved as Representative Item. Duplicate keys within the
// same source list are ignored after their first (highest-ranked) appearance.
// Results are sorted by Score descending, with deterministic tie-breaking by
// best single-source rank then first-seen order.
func FuseKeyedRRF[K comparable, T any](lists map[string][]T, keyFn func(T) K, k int) []KeyedResult[K, T] {
	if len(lists) == 0 {
		return []KeyedResult[K, T]{}
	}
	k = cmp.Or(k, 60)
	if k < 0 {
		k = 60
	}

	type entry struct {
		result   KeyedResult[K, T]
		bestRank int
		order    int
	}

	sources := slices.Sorted(maps.Keys(lists))
	byKey := make(map[K]*entry)
	nextOrder := 0

	for _, source := range sources {
		items := lists[source]
		seenInSource := make(map[K]struct{}, len(items))
		for idx, item := range items {
			key := keyFn(item)
			if _, dup := seenInSource[key]; dup {
				continue
			}
			seenInSource[key] = struct{}{}

			rank := idx + 1
			e, exists := byKey[key]
			if !exists {
				e = &entry{
					result: KeyedResult[K, T]{
						Key:   key,
						Item:  item,
						Ranks: make(map[string]int),
					},
					bestRank: rank,
					order:    nextOrder,
				}
				nextOrder++
				byKey[key] = e
			} else if rank < e.bestRank {
				e.bestRank = rank
			}

			e.result.Score += 1.0 / float64(k+rank)
			e.result.Ranks[source] = rank
		}
	}

	entries := make([]*entry, 0, len(byKey))
	for _, e := range byKey {
		entries = append(entries, e)
	}

	slices.SortFunc(entries, func(a, b *entry) int {
		if c := cmp.Compare(b.result.Score, a.result.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(a.bestRank, b.bestRank); c != 0 {
			return c
		}
		return cmp.Compare(a.order, b.order)
	})

	out := make([]KeyedResult[K, T], len(entries))
	for i, e := range entries {
		out[i] = e.result
	}
	return out
}
