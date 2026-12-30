package syncqueues

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLimitExcluded(t *testing.T) {
	for _, tc := range []struct {
		peerStep      []int
		excludeIds    []string
		excludedLimit int
	}{
		{
			peerStep:      []int{5, 4, 3, 2, 1},
			excludeIds:    []string{"excluded1", "excluded2"},
			excludedLimit: 10,
		},
	} {
		totalStep := make([]int, len(tc.peerStep)-1)
		totalStep[0] = tc.peerStep[0]
		for i := 1; i < len(tc.peerStep)-2; i++ {
			totalStep[i] = totalStep[i-1] + tc.peerStep[i] + 1
		}
		totalStep[len(totalStep)-1] = totalStep[len(totalStep)-2] + tc.peerStep[len(tc.peerStep)-1]
		l := NewLimit(tc.peerStep, totalStep, tc.excludeIds, tc.excludedLimit)

		// Test regular peers
		for j := 0; j < len(tc.peerStep); j++ {
			for i := 0; i < tc.peerStep[j]; i++ {
				require.True(t, l.Take(fmt.Sprint(j)))
			}
			require.False(t, l.Take(fmt.Sprint(j)))
		}
		require.Equal(t, len(tc.peerStep)-1, l.counter)
		require.Equal(t, totalStep[len(totalStep)-1], l.total)

		// Test excluded peers
		for _, id := range tc.excludeIds {
			for i := 0; i < tc.excludedLimit; i++ {
				require.True(t, l.Take(id))
			}
			require.False(t, l.Take(id))
		}

		// Release regular peers
		for j := 0; j < len(tc.peerStep); j++ {
			for i := 0; i < tc.peerStep[j]; i++ {
				l.Release(fmt.Sprint(j))
			}
		}
		require.Equal(t, 0, l.counter)
		require.Equal(t, 0, l.total)

		// Release excluded peers
		for _, id := range tc.excludeIds {
			for i := 0; i < tc.excludedLimit; i++ {
				l.Release(id)
			}
		}
		require.Equal(t, 0, l.excludedTotal)
	}
}

func TestLimit_ReleaseInMiddleStep(t *testing.T) {
	l := NewLimit([]int{3, 2, 1}, []int{2, 4}, nil, 0)
	require.True(t, l.Take("p1"))
	require.True(t, l.Take("p1"))
	require.True(t, l.Take("p2"))
	require.Equal(t, 1, l.counter)

	l.Release("p1")
	assert.Equal(t, 2, l.total)
	assert.Equal(t, 1, l.counter, "a total of 2 is still in the second step")

	l.Release("p1")
	assert.Equal(t, 0, l.counter)
}

func TestLimit_CounterMatchesTotal(t *testing.T) {
	const operations = 5000
	steps := []int{3, 6, 6, 9}
	l := NewLimit([]int{5, 4, 3, 2, 1}, []int{3, 6, 6, 9}, nil, 0)
	rnd := rand.New(rand.NewPCG(1, 1))
	for range operations {
		id := fmt.Sprint(rnd.IntN(8))
		if rnd.IntN(2) == 0 {
			l.Take(id)
		} else {
			l.Release(id)
		}
		want := 0
		for _, step := range steps {
			if l.total >= step {
				want++
			}
		}
		require.Equal(t, want, l.counter, "total %d", l.total)
	}
}
