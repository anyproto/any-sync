package authclient

import (
	"bytes"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/nodeconf"
)

// maxSeconds is the longest time in seconds a time.Duration holds.
const maxSeconds = uint64(math.MaxInt64 / int64(time.Second))

// receipt is a receipt as the client reads it, once, when it arrives: the bytes to
// present and the base fields to plan with. It never changes.
type receipt struct {
	raw    []byte
	grants []*authproto.Grant
	// issuedAt and validUntil are unix seconds of the coordinator's clock
	issuedAt   uint64
	validUntil uint64
	// offset is the coordinator's clock minus the local one when the receipt arrived, in
	// seconds: the end of the receipt is judged by the clock that set it
	offset int64
	// measured tells that offset was taken on arrival; a saved receipt has none
	measured bool
}

// clock returns the coordinator's time at the local time, in unix seconds.
func (r *receipt) clock(local time.Time) uint64 {
	return uint64(max(local.Unix()+r.offset, 0))
}

// until returns the time from the local time to an end the coordinator has set, negative
// once it has passed.
func (r *receipt) until(end uint64, local time.Time) time.Duration {
	now := r.clock(local)
	// the clock counts whole seconds: the part of the second the local time is in has gone
	gone := time.Duration(local.Nanosecond())
	if end > now {
		return time.Duration(min(end-now, maxSeconds))*time.Second - gone
	}
	return -time.Duration(min(now-end, maxSeconds-1))*time.Second - gone
}

// age returns the time since the coordinator signed the receipt, at the local time.
func (r *receipt) age(local time.Time) time.Duration {
	return -r.until(r.issuedAt, local)
}

// signedBefore reports whether the coordinator signed the receipt shortly before the held
// one: the answer of a replica that still has the older receipt in its cache, or whose
// clock is behind.
func (r *receipt) signedBefore(held *receipt) bool {
	return r != nil && held != nil && r.issuedAt < held.issuedAt && held.issuedAt-r.issuedAt <= uint64(staleWindow/time.Second)
}

// signedWith reports whether the coordinator signed another receipt in the second of the
// held one: which of the two is the newer is open.
func (r *receipt) signedWith(held *receipt) bool {
	return r != nil && held != nil && r.issuedAt == held.issuedAt && !sameReceipt(r, held)
}

// withClock returns the receipt judged by the clock that other has measured.
func (r *receipt) withClock(other *receipt) *receipt {
	timed := *r
	timed.offset, timed.measured = other.offset, other.measured
	return &timed
}

// remaining returns the life the receipt has left at the local time.
func (r *receipt) remaining(local time.Time) time.Duration {
	return r.until(r.validUntil, local)
}

// live reports whether the grant has not ended at the coordinator's time now.
func (r *receipt) live(g *authproto.Grant, now uint64) bool {
	return min(g.GetValidUntil(), r.validUntil) > now
}

// horizon returns the coordinator's time at which the next grant, or the receipt, ends;
// zero when all have ended or there is no receipt.
func (r *receipt) horizon(local time.Time) (end uint64) {
	if r == nil {
		return 0
	}
	now := r.clock(local)
	if r.validUntil > now {
		end = r.validUntil
	}
	for _, g := range r.grants {
		if r.live(g, now) {
			end = min(end, g.GetValidUntil())
		}
	}
	return end
}

// nextEnd returns the local time of the horizon; zero when there is none.
func (r *receipt) nextEnd(local time.Time) (at time.Time) {
	end := r.horizon(local)
	if end == 0 {
		return at
	}
	return local.Add(r.until(end, local))
}

// mayCover reports whether a grant of the receipt could cover the write at the local time.
// A grant with a permission or a scope this version does not know could: the node decides.
// A grant for single spaces does not cover a write without a space.
func (r *receipt) mayCover(w write, local time.Time) bool {
	return r.mayCoverAt(w, r.clock(local))
}

// couldCover reports whether a grant of the receipt could cover the write at the local
// time, or at the last second of the receipt once it has ended: a receipt that was not
// renewed says what it said while it ran.
func (r *receipt) couldCover(w write, local time.Time) bool {
	// a receipt that ends at zero has no last second
	if r.validUntil == 0 {
		return false
	}
	return r.mayCoverAt(w, min(r.clock(local), r.validUntil-1))
}

// mayCoverAt is mayCover at the coordinator's time now.
func (r *receipt) mayCoverAt(w write, now uint64) bool {
	if w.perm == authproto.Permission_PermUnspecified {
		return false
	}
	for _, g := range r.grants {
		if !r.live(g, now) || !permMayMatch(g.GetPerms(), w.perm) {
			continue
		}
		switch scope := g.GetScope().(type) {
		case *authproto.Grant_AllSpaces:
			if scope.AllSpaces {
				return true
			}
		case *authproto.Grant_Spaces:
			if w.spaceId != "" && slices.Contains(scope.Spaces.GetSpaceIds(), w.spaceId) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// rights returns what the live grants of the receipt give at the local time, whatever
// their ends: the permissions per scope. Two receipts of the same grants renewed at
// different times give the same rights.
func (r *receipt) rights(local time.Time) map[string]struct{} {
	res := map[string]struct{}{}
	if r == nil {
		return res
	}
	now := r.clock(local)
	for _, g := range r.grants {
		if !r.live(g, now) {
			continue
		}
		var scopes []string
		switch scope := g.GetScope().(type) {
		case *authproto.Grant_AllSpaces:
			if !scope.AllSpaces {
				continue
			}
			scopes = []string{"*"}
		case *authproto.Grant_Spaces:
			scopes = scope.Spaces.GetSpaceIds()
		default:
			scopes = []string{"?"}
		}
		for _, perm := range g.GetPerms() {
			if perm == authproto.Permission_PermUnspecified {
				continue
			}
			for _, scope := range scopes {
				res[strconv.Itoa(int(perm))+"/"+scope] = struct{}{}
			}
		}
	}
	return res
}

// gives reports whether the rights hold the right, as it is or for all spaces.
func gives(rights map[string]struct{}, right string) bool {
	if _, ok := rights[right]; ok {
		return true
	}
	perm, _, _ := strings.Cut(right, "/")
	_, ok := rights[perm+"/*"]
	return ok
}

// sameReceipt reports whether the two are the same bytes, or both none.
func sameReceipt(a, b *receipt) bool {
	if a == nil || b == nil {
		return a == b
	}
	return bytes.Equal(a.raw, b.raw)
}

// permMayMatch reports whether the permissions hold perm or one this version does not know.
func permMayMatch(perms []authproto.Permission, perm authproto.Permission) bool {
	return slices.ContainsFunc(perms, func(p authproto.Permission) bool {
		_, known := authproto.Permission_name[int32(p)]
		return p == perm || !known
	})
}

// write is a kind of write to the nodes: a permission in a space, or in none.
type write struct {
	spaceId string
	perm    authproto.Permission
}

// receiptNode reports whether nodes of the type get the receipt.
func receiptNode(t nodeconf.NodeType) bool {
	return t == nodeconf.NodeTypeTree || t == nodeconf.NodeTypeFile || t == nodeconf.NodeTypeFileV2
}

// nodePerm returns the permission a node of the types asks for.
func nodePerm(types []nodeconf.NodeType) authproto.Permission {
	if slices.Contains(types, nodeconf.NodeTypeTree) {
		return authproto.Permission_SyncWrite
	}
	return authproto.Permission_FileWrite
}
