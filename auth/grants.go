package auth

import (
	"encoding/binary"
	"maps"
	"slices"

	"github.com/anyproto/any-sync/auth/authproto"
)

// MergeGrants returns the union of the grants in the form a receipt carries it: the latest
// end per permission and scope, capped by limit, without the rights that have ended by now.
// Permissions with the same scope and end share a grant, and so do the spaces with the same
// permissions and end. The result does not depend on the order of the input.
// A grant without a known scope and an unspecified permission add nothing.
func MergeGrants(grants []*authproto.Grant, now, limit uint64) []*authproto.Grant {
	all := map[authproto.Permission]uint64{}
	spaces := map[string]map[authproto.Permission]uint64{}
	for _, g := range grants {
		until := min(g.GetValidUntil(), limit)
		if until <= now {
			continue
		}
		switch {
		case g.GetAllSpaces():
			raiseEnds(all, g.Perms, until)
		case g.GetSpaces() != nil:
			for _, spaceId := range g.GetSpaces().SpaceIds {
				if spaceId == "" {
					continue
				}
				ends := spaces[spaceId]
				if ends == nil {
					ends = map[authproto.Permission]uint64{}
					spaces[spaceId] = ends
				}
				raiseEnds(ends, g.Perms, until)
			}
		}
	}

	var res []*authproto.Grant
	for _, group := range groupByEnd(all) {
		res = append(res, &authproto.Grant{
			Perms:      group.perms,
			ValidUntil: group.until,
			Scope:      &authproto.Grant_AllSpaces{AllSpaces: true},
		})
	}

	// spaces that hold the same permissions until the same end share a grant
	spaceIds := map[string][]string{}
	groups := map[string]permGroup{}
	for spaceId, ends := range spaces {
		// a right for all spaces that lasts as long makes the one for a space redundant
		maps.DeleteFunc(ends, func(perm authproto.Permission, until uint64) bool { return all[perm] >= until })
		for _, group := range groupByEnd(ends) {
			key := group.key()
			groups[key] = group
			spaceIds[key] = append(spaceIds[key], spaceId)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		slices.Sort(spaceIds[key])
		res = append(res, &authproto.Grant{
			Perms:      groups[key].perms,
			ValidUntil: groups[key].until,
			Scope:      &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: spaceIds[key]}},
		})
	}
	return res
}

// raiseEnds keeps the later end for every specified permission.
func raiseEnds(ends map[authproto.Permission]uint64, perms []authproto.Permission, until uint64) {
	for _, perm := range perms {
		if perm != authproto.Permission_PermUnspecified {
			ends[perm] = max(ends[perm], until)
		}
	}
}

// permGroup is the permissions that last until the same end.
type permGroup struct {
	perms []authproto.Permission
	until uint64
}

// key orders groups by end, then by permissions.
func (g permGroup) key() string {
	key := binary.BigEndian.AppendUint64(nil, g.until)
	for _, perm := range g.perms {
		key = binary.BigEndian.AppendUint32(key, uint32(perm))
	}
	return string(key)
}

// groupByEnd groups the permissions by their end: ends ascending, permissions sorted.
func groupByEnd(ends map[authproto.Permission]uint64) (groups []permGroup) {
	byEnd := map[uint64][]authproto.Permission{}
	for perm, until := range ends {
		byEnd[until] = append(byEnd[until], perm)
	}
	for _, until := range slices.Sorted(maps.Keys(byEnd)) {
		slices.Sort(byEnd[until])
		groups = append(groups, permGroup{perms: byEnd[until], until: until})
	}
	return groups
}

// permCount is the number of permissions this version acts on.
const permCount = 2

// permEnds holds, per permission this version acts on, the unix second its right ends at.
// Zero is no right.
type permEnds [permCount]uint64

// raise keeps the later end per permission and reports whether anything changed.
func (e *permEnds) raise(other permEnds) (changed bool) {
	for i, until := range other {
		if until > e[i] {
			e[i] = until
			changed = true
		}
	}
	return changed
}

// includes reports whether every right of other lasts at least as long here.
func (e *permEnds) includes(other permEnds) bool {
	for i, until := range other {
		if until > e[i] {
			return false
		}
	}
	return true
}

// permIndex returns the slot of a permission in permEnds. A permission this version
// does not know has none, so it never grants anything.
func permIndex(perm authproto.Permission) (idx int, ok bool) {
	switch perm {
	case authproto.Permission_SyncWrite:
		return 0, true
	case authproto.Permission_FileWrite:
		return 1, true
	}
	return 0, false
}

// grantSet is a union of grants: the end of every right, for all spaces and per space.
type grantSet struct {
	spaces map[string]permEnds
	all    permEnds
}

// newGrantSet builds the set of a receipt. Each grant counts until the earlier of its own
// end and limit. A grant with a scope this version does not know is left out.
func newGrantSet(grants []*authproto.Grant, limit uint64) (set grantSet) {
	for _, g := range grants {
		var ends permEnds
		until := min(g.GetValidUntil(), limit)
		for _, perm := range g.GetPerms() {
			if idx, ok := permIndex(perm); ok {
				ends[idx] = until
			}
		}
		switch {
		case g.GetAllSpaces():
			set.all.raise(ends)
		case g.GetSpaces() != nil:
			for _, spaceId := range g.GetSpaces().SpaceIds {
				if spaceId != "" {
					set.raiseSpace(spaceId, ends)
				}
			}
		}
	}
	return set
}

func (s *grantSet) raiseSpace(spaceId string, ends permEnds) (changed bool) {
	cur := s.spaces[spaceId]
	if !cur.raise(ends) {
		return false
	}
	if s.spaces == nil {
		s.spaces = map[string]permEnds{}
	}
	s.spaces[spaceId] = cur
	return true
}

// merge adds the rights of other and reports whether anything changed.
func (s *grantSet) merge(other *grantSet) (changed bool) {
	changed = s.all.raise(other.all)
	for spaceId, ends := range other.spaces {
		if s.raiseSpace(spaceId, ends) {
			changed = true
		}
	}
	return changed
}

// prune drops the spaces whose rights have all ended at now.
func (s *grantSet) prune(now uint64) {
	maps.DeleteFunc(s.spaces, func(_ string, ends permEnds) bool {
		return !slices.ContainsFunc(ends[:], func(end uint64) bool { return end > now })
	})
}

// empty reports whether the set holds no right.
func (s *grantSet) empty() bool {
	return s.all == permEnds{} && len(s.spaces) == 0
}

// includes reports whether every right of other lasts at least as long here.
func (s *grantSet) includes(other *grantSet) bool {
	if !s.all.includes(other.all) {
		return false
	}
	for spaceId, ends := range other.spaces {
		if cur := s.spaces[spaceId]; !cur.includes(ends) {
			return false
		}
	}
	return true
}

// end returns the latest end of a right that covers the permission in the space, 0 if none.
// A right for one space does not cover an action without a space.
func (s *grantSet) end(perm authproto.Permission, spaceId string) uint64 {
	idx, ok := permIndex(perm)
	if !ok {
		return 0
	}
	until := s.all[idx]
	if spaceId != "" && s.spaces != nil {
		until = max(until, s.spaces[spaceId][idx])
	}
	return until
}
