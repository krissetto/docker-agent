package fusion

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuseKeyedRRF_Empty(t *testing.T) {
	t.Parallel()

	out := FuseKeyedRRF(nil, func(s string) string { return s }, 60)
	assert.Empty(t, out)

	out = FuseKeyedRRF(map[string][]string{"a": {}}, func(s string) string { return s }, 60)
	assert.Empty(t, out)
}

func TestFuseKeyedRRF_CombinesAndRanksDeterministically(t *testing.T) {
	t.Parallel()

	type item struct {
		id  string
		tag string
	}

	lists := map[string][]item{
		"bm25": {
			{id: "a", tag: "from-bm25"},
			{id: "b", tag: "from-bm25"},
			{id: "c", tag: "from-bm25"},
		},
		"vec": {
			{id: "b", tag: "from-vec"},
			{id: "d", tag: "from-vec"},
			{id: "a", tag: "from-vec"},
		},
	}

	out := FuseKeyedRRF(lists, func(it item) string { return it.id }, 60)
	require.Len(t, out, 4)

	// "b": 1/62 (bm25 rank 2) + 1/61 (vec rank 1)
	// "a": 1/61 (bm25 rank 1) + 1/63 (vec rank 3)
	// "d": 1/62 (vec rank 2)
	// "c": 1/63 (bm25 rank 3)
	assert.Equal(t, "b", out[0].Key)
	assert.Equal(t, "from-bm25", out[0].Item.tag) // sorted source "bm25" comes before "vec"
	assert.Equal(t, map[string]int{"bm25": 2, "vec": 1}, out[0].Ranks)
	assert.InDelta(t, 1.0/62.0+1.0/61.0, out[0].Score, 1e-12)

	assert.Equal(t, "a", out[1].Key)
	assert.Equal(t, map[string]int{"bm25": 1, "vec": 3}, out[1].Ranks)
	assert.InDelta(t, 1.0/61.0+1.0/63.0, out[1].Score, 1e-12)

	assert.Equal(t, "d", out[2].Key)
	assert.Equal(t, "c", out[3].Key)
}

func TestFuseKeyedRRF_DeduplicatesWithinSameSourceAndDefaultsK(t *testing.T) {
	t.Parallel()

	lists := map[string][]string{
		"s1": {"x", "x", "y"},
	}

	out := FuseKeyedRRF(lists, func(s string) string { return s }, 0)
	require.Len(t, out, 2)
	assert.Equal(t, "x", out[0].Key)
	assert.InDelta(t, 1.0/61.0, out[0].Score, 1e-12)
	assert.Equal(t, "y", out[1].Key)
	assert.InDelta(t, 1.0/63.0, out[1].Score, 1e-12)
}
