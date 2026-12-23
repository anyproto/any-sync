package ocache2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeyLocks_FIFOAndCompaction(t *testing.T) {
	locks := make(keyLocks[string, int, int])
	assert.Nil(t, locks.front("k"))

	// Reserve 33 tickets (cap=64) so head pops trigger slices.Clone compaction at len=10.
	var tickets []*ticket[int, int]
	for i := range 33 {
		self, pred := locks.reserve("k")
		if i == 0 {
			assert.Nil(t, pred)
		} else {
			assert.Equal(t, tickets[i-1], pred)
		}
		tickets = append(tickets, self)
	}
	require.Equal(t, tickets[0], locks.front("k"))
	require.Greater(t, cap(locks["k"]), 16)
	assert.Nil(t, locks.predecessorDone("k", tickets[0]))

	compacted := false
	for i, tk := range tickets {
		assert.Equal(t, tk, locks.front("k"))
		prevCap := cap(locks["k"])
		locks.leave("k", tk)
		select {
		case <-tk.done:
		default:
			require.Fail(t, "ticket done channel must close on leave", "index=%d", i)
		}
		if cur := locks["k"]; len(cur) > 0 && cap(cur) < prevCap-1 {
			assert.LessOrEqual(t, cap(cur), 16)
			compacted = true
		}
	}
	assert.True(t, compacted)
	// Leaving an absent ticket is a safe no-op.
	locks.leave("k", tickets[0])
	assert.Nil(t, locks.front("k"))
	assert.Empty(t, locks)
}

func TestKeyLocks_NonHeadWithdrawalCompaction(t *testing.T) {
	locks := make(keyLocks[string, int, int])
	var tickets []*ticket[int, int]
	for range 20 {
		self, _ := locks.reserve("k")
		tickets = append(tickets, self)
	}
	require.Greater(t, cap(locks["k"]), 16)

	// Withdraw tickets[1..12] from behind the head to trigger non-head compaction.
	for i := 1; i <= 12; i++ {
		locks.leave("k", tickets[i])
	}
	assert.Equal(t, tickets[0], locks.front("k"))
	assert.Equal(t, 8, len(locks["k"]))
	assert.LessOrEqual(t, cap(locks["k"]), 16)

	// Remaining tickets drain in strict FIFO order.
	locks.leave("k", tickets[0])
	for i := 13; i < 20; i++ {
		assert.Equal(t, tickets[i], locks.front("k"))
		locks.leave("k", tickets[i])
	}
	assert.Empty(t, locks)
}

func TestKeyLocks_MiddleWithdrawalWakesSuccessor(t *testing.T) {
	locks := make(keyLocks[string, int, int])
	t1, p1 := locks.reserve("k")
	require.Nil(t, p1)
	t2, p2 := locks.reserve("k")
	require.Equal(t, t1, p2)
	t3, p3 := locks.reserve("k")
	require.Equal(t, t2, p3)

	locks.leave("k", t2)
	select {
	case <-t2.done:
	default:
		require.Fail(t, "middle ticket done channel must close")
	}
	assert.Equal(t, (<-chan struct{})(t1.done), locks.predecessorDone("k", t3))
	assert.Equal(t, t1, locks.front("k"))

	locks.leave("k", t1)
	assert.Equal(t, t3, locks.front("k"))
	assert.Nil(t, locks.predecessorDone("k", t3))

	locks.leave("k", t3)
	assert.Empty(t, locks)
}

func TestKeyLocks_TryShareRevoke(t *testing.T) {
	locks := make(keyLocks[string, int, int])
	payload := 42
	claimed := 7

	tShared := locks.share("k", &payload)
	require.Equal(t, tShared, locks.front("k"))
	assert.Nil(t, locks.try("k"))

	revoked := locks.revoke("k")
	require.Equal(t, &payload, revoked)
	assert.Nil(t, locks.revoke("k"))
	assert.Equal(t, tShared, locks.front("k"))

	locks.leave("k", tShared)
	tTry := locks.try("k")
	require.NotNil(t, tTry)
	tTry.claiming = &claimed
	assert.Equal(t, tTry, locks.front("k"))
	locks.leave("k", tTry)
	assert.Nil(t, tTry.claiming)
	assert.Empty(t, locks)
}
