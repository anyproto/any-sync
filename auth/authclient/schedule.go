package authclient

import (
	"math/rand/v2"
	"time"
)

const (
	// renewFloor is the shortest time between a fetch and the renewal that follows it,
	// for a receipt whose end the fetch has not moved
	renewFloor = 15 * time.Minute
	// minRenew is the shortest time to a renewal of any receipt
	minRenew = time.Second
	// cacheAge is how long the coordinator may answer with a receipt it has signed before
	cacheAge = time.Minute
	// staleWindow is how much earlier than the receipt held an answer may be signed and
	// still be taken for the cache of a replica: the age of the cache and the difference
	// of the replicas' clocks
	staleWindow = 2 * cacheAge
	// endSpread is the most the fetch at the end of a receipt is put off by: receipts that
	// end together are not asked for together
	endSpread = 5 * time.Minute
	// a receipt without grants is asked for again after the time the coordinator names
	defaultRetryAfter = 6 * time.Hour
	minRetryAfter     = 5 * time.Minute
	maxRetryAfter     = 24 * time.Hour
	// a failed fetch is tried again after a pause that doubles up to its limit
	minBackoff = 30 * time.Second
	maxBackoff = 15 * time.Minute
	// after a purchase the grants are asked for often at first, then slower, then no more
	expectFast       = 10 * time.Second
	expectFastWindow = 2 * time.Minute
	expectSlow       = time.Minute
	expectWindow     = 15 * time.Minute
	// lostPause is the shortest time between the starts of two waits for a right an
	// answer has dropped
	lostPause = time.Hour

	fetchTimeout = 30 * time.Second
	// saveRetry is the pause before a save that failed is tried again
	saveRetry    = time.Minute
	checkTimeout = 10 * time.Second
	// checkRetry is the pause before a node that did not answer is asked again
	checkRetry    = 30 * time.Second
	checkAttempts = 3
	// denialRecheck is how often a node is asked whether it still refuses a write
	denialRecheck = 15 * time.Minute
	// refetchPause is the shortest time between fetches that a refusal causes
	refetchPause = time.Minute
	// lateSlack is how late the worker may wake before a connection wakes it
	lateSlack = 5 * time.Second
	// maxRefusals bounds the refusals the client keeps track of
	maxRefusals = 1024
)

// renewAfter returns the time to the renewal of a receipt with grants, from the time to
// its next end, of a grant or its own. A receipt is renewed before that end: one whose
// end slides forward with every fetch at half the time, however short. One whose end
// stays, set by a grant, waits for the floor as well, so the renewals do not pile up
// before the end, and is asked for at the end at the latest.
func renewAfter(remaining time.Duration, slides bool) time.Duration {
	switch {
	case remaining <= 0:
		return renewFloor
	case slides:
		return max(remaining/2, minRenew)
	}
	return max(min(max(remaining/2, renewFloor), remaining), minRenew)
}

// againAfter returns the time to the next fetch when the coordinator has answered with the
// receipt the client holds, as its cache does for a short time. Asking sooner than the
// receipt is old would get it again, so the pause grows with its age. Once the end the
// client had planned to has passed, only a new receipt tells more; before it, the fetch
// does not pass that end.
func againAfter(remaining, age time.Duration, slides, ended bool) time.Duration {
	if ended {
		return min(max(age, minRenew), renewFloor)
	}
	return max(min(max(renewAfter(remaining, slides), age), remaining), minRenew)
}

// spreadAfter returns the most the fetch at an end that stays is put off by: as long as
// the wait for the end, endSpread at most, and half of the life the receipt has after
// that end, since the receipt itself is asked for before it ends.
func spreadAfter(remaining, life time.Duration) time.Duration {
	spread := min(remaining, endSpread)
	if life > remaining {
		spread = min(spread, (life-remaining)/2)
	}
	return spread
}

// retryAfter returns the time the coordinator asks to wait, in its bounds.
func retryAfter(seconds uint32) time.Duration {
	d := time.Duration(seconds) * time.Second
	if d == 0 {
		d = defaultRetryAfter
	}
	return min(max(d, minRetryAfter), maxRetryAfter)
}

// emptyAfter returns the time to the next fetch of a receipt without grants: what the
// coordinator asks for, and no later than the end of the receipt.
func emptyAfter(seconds uint32, remaining time.Duration) time.Duration {
	return min(retryAfter(seconds), max(remaining, renewFloor))
}

// backoff returns the pause after the given number of failed fetches in a row.
func backoff(fails int, jitter func(time.Duration) time.Duration) time.Duration {
	base := min(minBackoff<<min(max(fails-1, 0), 16), maxBackoff)
	return min(max(base*3/4+jitter(base/2), minBackoff), maxBackoff)
}

// expectAfter returns the time to the next fetch while new grants are awaited, and
// whether the wait goes on.
func expectAfter(waited time.Duration) (delay time.Duration, more bool) {
	switch {
	case waited < expectFastWindow:
		return expectFast, true
	case waited < expectWindow:
		return expectSlow, true
	}
	return 0, false
}

// randomUpTo returns a random duration below d.
func randomUpTo(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return rand.N(d)
}
