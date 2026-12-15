package auth

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/anyproto/any-sync/auth/authproto"
)

const (
	permSync = authproto.Permission_SyncWrite
	permFile = authproto.Permission_FileWrite
)

func assertGrants(t *testing.T, expected, actual []*authproto.Grant) {
	t.Helper()
	require.Len(t, actual, len(expected), "%v", actual)
	for i := range expected {
		assert.True(t, proto.Equal(expected[i], actual[i]), "grant %d: expected %v, got %v", i, expected[i], actual[i])
	}
}

func TestMergeGrants(t *testing.T) {
	const now, limit = uint64(1000), uint64(5000)
	someSpaces := func(until uint64, perms []authproto.Permission, spaceIds ...string) *authproto.Grant {
		return &authproto.Grant{Perms: perms, ValidUntil: until, Scope: &authproto.Grant_Spaces{Spaces: &authproto.SpaceList{SpaceIds: spaceIds}}}
	}
	for _, tc := range []struct {
		name     string
		grants   []*authproto.Grant
		expected []*authproto.Grant
	}{
		{name: "nothing"},
		{
			name:     "one grant stays",
			grants:   []*authproto.Grant{allSpaces(2000, permSync, permFile)},
			expected: []*authproto.Grant{allSpaces(2000, permSync, permFile)},
		},
		{
			name:     "the same permissions and scope: the latest end",
			grants:   []*authproto.Grant{allSpaces(2000, permSync), allSpaces(3000, permSync), allSpaces(2500, permSync)},
			expected: []*authproto.Grant{allSpaces(3000, permSync)},
		},
		{
			name:     "the latest end per permission",
			grants:   []*authproto.Grant{allSpaces(2000, permSync, permFile), allSpaces(3000, permFile)},
			expected: []*authproto.Grant{allSpaces(2000, permSync), allSpaces(3000, permFile)},
		},
		{
			name:     "permissions with the same end share a grant",
			grants:   []*authproto.Grant{allSpaces(2000, permFile), allSpaces(2000, permSync)},
			expected: []*authproto.Grant{allSpaces(2000, permSync, permFile)},
		},
		{
			name:     "capped by the limit",
			grants:   []*authproto.Grant{allSpaces(9000, permSync), allSpaces(4000, permFile)},
			expected: []*authproto.Grant{allSpaces(4000, permFile), allSpaces(limit, permSync)},
		},
		{
			name:   "ended grants are left out",
			grants: []*authproto.Grant{allSpaces(now, permSync), allSpaces(now-1, permFile), allSpaces(0, permSync)},
		},
		{
			name: "unspecified permissions and unknown scopes add nothing",
			grants: []*authproto.Grant{
				allSpaces(2000, authproto.Permission_PermUnspecified),
				{Perms: []authproto.Permission{permSync}, ValidUntil: 2000},
				{Perms: []authproto.Permission{permSync}, ValidUntil: 2000, Scope: &authproto.Grant_AllSpaces{}},
				someSpaces(2000, []authproto.Permission{permSync}),
				nil,
			},
		},
		{
			name:     "a permission of a later version is carried",
			grants:   []*authproto.Grant{allSpaces(2000, authproto.Permission(77), permSync)},
			expected: []*authproto.Grant{allSpaces(2000, permSync, authproto.Permission(77))},
		},
		{
			name: "spaces with the same permissions and end share a grant",
			grants: []*authproto.Grant{
				someSpaces(2000, []authproto.Permission{permSync}, "b"),
				someSpaces(2000, []authproto.Permission{permSync}, "a", "b"),
				someSpaces(3000, []authproto.Permission{permSync, permFile}, "c"),
				someSpaces(2000, []authproto.Permission{permFile}, "a"),
			},
			expected: []*authproto.Grant{
				someSpaces(2000, []authproto.Permission{permSync}, "b"),
				someSpaces(2000, []authproto.Permission{permSync, permFile}, "a"),
				someSpaces(3000, []authproto.Permission{permSync, permFile}, "c"),
			},
		},
		{
			name: "a right for all spaces makes a shorter one for a space redundant",
			grants: []*authproto.Grant{
				allSpaces(3000, permSync),
				someSpaces(3000, []authproto.Permission{permSync}, "a"),
				someSpaces(2000, []authproto.Permission{permSync, permFile}, "b"),
				someSpaces(4000, []authproto.Permission{permSync}, "c"),
			},
			expected: []*authproto.Grant{
				allSpaces(3000, permSync),
				someSpaces(2000, []authproto.Permission{permFile}, "b"),
				someSpaces(4000, []authproto.Permission{permSync}, "c"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertGrants(t, tc.expected, MergeGrants(tc.grants, now, limit))
			// any order of the input gives the same grants, and the result is a fixed point
			rnd := rand.New(rand.NewSource(1))
			for range 20 {
				shuffled := append([]*authproto.Grant(nil), tc.grants...)
				rnd.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
				assertGrants(t, tc.expected, MergeGrants(shuffled, now, limit))
			}
			assertGrants(t, tc.expected, MergeGrants(tc.expected, now, limit))
		})
	}
	t.Run("the input is left as it is", func(t *testing.T) {
		grant := allSpaces(9000, permFile, permSync)
		MergeGrants([]*authproto.Grant{grant}, now, limit)
		assert.True(t, proto.Equal(allSpaces(9000, permFile, permSync), grant))
	})
}

// A node reads merged grants the way it reads the grants they come from.
func TestMergeGrants_SameRights(t *testing.T) {
	const now, limit = uint64(1000), uint64(5000)
	spaces := []string{"a", "b", "c"}
	perms := []authproto.Permission{permSync, permFile, authproto.Permission(77), authproto.Permission_PermUnspecified}
	rnd := rand.New(rand.NewSource(7))
	for range 300 {
		var grants []*authproto.Grant
		for range rnd.Intn(6) {
			grant := &authproto.Grant{ValidUntil: uint64(500 + rnd.Intn(6000))}
			for _, perm := range perms {
				if rnd.Intn(2) == 0 {
					grant.Perms = append(grant.Perms, perm)
				}
			}
			switch rnd.Intn(3) {
			case 0:
				grant.Scope = &authproto.Grant_AllSpaces{AllSpaces: true}
			case 1:
				list := &authproto.SpaceList{}
				for _, spaceId := range spaces {
					if rnd.Intn(2) == 0 {
						list.SpaceIds = append(list.SpaceIds, spaceId)
					}
				}
				grant.Scope = &authproto.Grant_Spaces{Spaces: list}
			}
			grants = append(grants, grant)
		}
		original := newGrantSet(grants, limit)
		merged := newGrantSet(MergeGrants(grants, now, limit), limit)
		for _, perm := range perms {
			for _, spaceId := range append(spaces, "", "other") {
				// what has ended by now may be gone; what still runs ends when it did
				expected := original.end(perm, spaceId)
				if expected <= now {
					expected = 0
				}
				assert.Equal(t, expected, merged.end(perm, spaceId), "%v %q of %v", perm, spaceId, grants)
			}
		}
	}
}

func TestGrantSet(t *testing.T) {
	var set grantSet
	assert.Zero(t, set.end(permSync, "a"))
	assert.True(t, set.includes(&grantSet{}))

	first := newGrantSet([]*authproto.Grant{allSpaces(2000, permSync), inSpaces(3000, permFile, "a")}, 2500)
	assert.Equal(t, uint64(2000), first.end(permSync, "a"))
	assert.Equal(t, uint64(2500), first.end(permFile, "a"), "capped by the limit")
	assert.Zero(t, first.end(permFile, "b"))
	assert.Zero(t, first.end(permFile, ""))
	assert.Zero(t, first.end(authproto.Permission(77), "a"))

	assert.False(t, set.includes(&first))
	assert.True(t, set.merge(&first))
	assert.True(t, set.includes(&first))
	assert.False(t, set.merge(&first), "merging what is there changes nothing")

	longer := newGrantSet([]*authproto.Grant{allSpaces(2100, permSync), inSpaces(100, permFile, "a"), inSpaces(100, permSync, "b")}, 9000)
	assert.False(t, set.includes(&longer))
	assert.True(t, set.merge(&longer))
	assert.Equal(t, uint64(2100), set.end(permSync, "a"))
	assert.Equal(t, uint64(2500), set.end(permFile, "a"), "an earlier end takes nothing away")
	assert.Equal(t, uint64(2100), set.end(permSync, "b"))
	assert.True(t, set.includes(&first))
	assert.True(t, set.includes(&longer))
}

// An empty space id names no space: it gives no right and takes no place.
func TestGrants_EmptySpaceId(t *testing.T) {
	set := newGrantSet([]*authproto.Grant{inSpaces(2000, permSync, "", "a")}, 9000)
	assert.Len(t, set.spaces, 1)
	assert.Equal(t, uint64(2000), set.end(permSync, "a"))
	assert.Zero(t, set.end(permSync, ""))

	onlyEmpty := newGrantSet([]*authproto.Grant{inSpaces(2000, permSync, "")}, 9000)
	assert.True(t, onlyEmpty.empty())

	merged := MergeGrants([]*authproto.Grant{inSpaces(2000, permSync, "", "a"), inSpaces(2000, permSync, "")}, 1000, 9000)
	require.Len(t, merged, 1)
	assert.Equal(t, []string{"a"}, merged[0].GetSpaces().SpaceIds)
}
