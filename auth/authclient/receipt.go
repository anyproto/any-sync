package authclient

import (
	"slices"
	"strconv"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/nodeconf"
)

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
}

// remaining returns the life the receipt has left at the local time.
func (r *receipt) remaining(local time.Time) time.Duration {
	return time.Duration(int64(r.validUntil)-r.clock(local)) * time.Second
}

// clock returns the coordinator's time at the local time, in unix seconds.
func (r *receipt) clock(local time.Time) int64 {
	return local.Unix() + r.offset
}

// mayCover reports whether a grant of the receipt could cover the write at the local time.
// A grant with a permission or a scope this version does not know could: the node decides.
// A grant for single spaces does not cover a write without a space.
func (r *receipt) mayCover(w write, local time.Time) bool {
	now := r.clock(local)
	for _, g := range r.grants {
		if int64(min(g.GetValidUntil(), r.validUntil)) <= now || !permMayMatch(g.GetPerms(), w.perm) {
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

// rights returns what the receipt gives, whatever the ends: the permissions per scope.
// Two receipts of the same grants renewed at different times give the same rights.
func (r *receipt) rights() map[string]struct{} {
	res := map[string]struct{}{}
	if r == nil {
		return res
	}
	for _, g := range r.grants {
		var scopes []string
		switch scope := g.GetScope().(type) {
		case *authproto.Grant_AllSpaces:
			scopes = []string{"*"}
		case *authproto.Grant_Spaces:
			scopes = scope.Spaces.GetSpaceIds()
		default:
			scopes = []string{"?"}
		}
		for _, perm := range g.GetPerms() {
			for _, scope := range scopes {
				res[strconv.Itoa(int(perm))+"/"+scope] = struct{}{}
			}
		}
	}
	return res
}

// permMayMatch reports whether the permissions hold perm or one this version does not know.
func permMayMatch(perms []authproto.Permission, perm authproto.Permission) bool {
	return slices.ContainsFunc(perms, func(p authproto.Permission) bool {
		if p == perm {
			return p != authproto.Permission_PermUnspecified
		}
		_, known := authproto.Permission_name[int32(p)]
		return !known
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

// permOf returns the permission a node of the types asks for.
func permOf(types []nodeconf.NodeType) authproto.Permission {
	if slices.Contains(types, nodeconf.NodeTypeTree) {
		return authproto.Permission_SyncWrite
	}
	return authproto.Permission_FileWrite
}
