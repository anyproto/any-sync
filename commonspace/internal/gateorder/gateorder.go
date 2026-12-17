// Package gateorder orders the peers that an object is read from.
package gateorder

import (
	"slices"

	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
)

// AllowedFirst returns the peers with those the gate allows a push to the space first:
// a peer that refuses the writes of this account may lack what its other devices have.
// Each group keeps the order of peers, and the gate is asked about a peer once. Without
// a gate, and when it refuses nobody, the result is peers itself; peers is never changed.
func AllowedFirst[P any](gate syncdeps.PushGate, spaceId string, peers []P, id func(P) string) []P {
	if gate == nil {
		return peers
	}
	refuses := func(p P) bool {
		return !gate.AllowPush(id(p), spaceId)
	}
	first := slices.IndexFunc(peers, refuses)
	if first < 0 {
		return peers
	}
	// the allowed fill the front and the refused the back, in reverse
	ordered := make([]P, len(peers))
	allowed := copy(ordered, peers[:first])
	refused := len(peers) - 1
	ordered[refused] = peers[first]
	for _, p := range peers[first+1:] {
		if refuses(p) {
			refused--
			ordered[refused] = p
		} else {
			ordered[allowed] = p
			allowed++
		}
	}
	slices.Reverse(ordered[allowed:])
	return ordered
}
