package acl

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/aclrecordproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/listtest"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/consensus/consensusclient"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/util/crypto"
)

// childSpace is the acl log of a child space that the service loads: "owner" owns the child, "member"
// and "other" are Writers in it, and "parent" is an account of the parent space that is not a member.
type childSpace struct {
	*fixture
	spaceId string
	keys    map[string]*accountdata.AccountKeys
	log     []*consensusproto.RawRecordWithId
}

func newChildSpace(t *testing.T) *childSpace {
	return newChildSpaceOf(t, newFixture(t))
}

func newChildSpaceOf(t *testing.T, fx *fixture) *childSpace {
	t.Cleanup(func() { fx.finish(t) })
	c := &childSpace{fixture: fx, spaceId: "childSpaceId", keys: map[string]*accountdata.AccountKeys{}}
	for _, name := range []string{"owner", "member", "other", "parent", "outsider"} {
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		c.keys[name] = keys
	}
	ownerAcl, err := list.NewInMemoryDerivedAcl(c.spaceId, c.keys["owner"])
	require.NoError(t, err)
	c.log = []*consensusproto.RawRecordWithId{ownerAcl.Root()}
	add, err := c.builder(t, "owner").BuildAccountsAdd(list.AccountsAddPayload{Additions: []list.AccountAdd{
		{Identity: c.pub("member"), Permissions: list.AclPermissionsWriter},
		{Identity: c.pub("other"), Permissions: list.AclPermissionsWriter},
	}})
	require.NoError(t, err)
	c.log = append(c.log, fx.accept(t, add))
	return c
}

func (c *childSpace) pub(name string) crypto.PubKey {
	return c.keys[name].SignKey.GetPublic()
}

// builder builds records as the account does, on the log the network serves
func (c *childSpace) builder(t *testing.T, name string) list.AclRecordBuilder {
	storage, err := list.NewInMemoryStorage(c.log[0].Id, c.log)
	require.NoError(t, err)
	l, err := list.BuildAclListWithIdentity(c.keys[name], storage, recordverifier.New(c.netKey.GetPublic()))
	require.NoError(t, err)
	return l.RecordBuilder()
}

func (c *childSpace) grant(name string, authority list.ParentAuthority) AddRecordOption {
	return WithParentAuthorizer(func(author crypto.PubKey) (list.ParentAuthority, error) {
		if author.Equals(c.pub(name)) {
			return authority, nil
		}
		return list.ParentAuthority{}, nil
	})
}

func (c *childSpace) removal(t *testing.T) *consensusproto.RawRecord {
	rec, err := c.builder(t, "parent").BuildAccountRemoveNoRotate([]crypto.PubKey{c.pub("other")})
	require.NoError(t, err)
	return rec
}

func (c *childSpace) ownershipChangeByParent(t *testing.T) *consensusproto.RawRecord {
	rec, err := c.builder(t, "parent").BuildOwnershipChangeByParent(list.OwnershipChangePayload{
		NewOwner:            c.pub("member"),
		OldOwnerPermissions: list.AclPermissionsAdmin,
	})
	require.NoError(t, err)
	return rec
}

// joined makes one record of the account out of the contents of several
func (c *childSpace) joined(t *testing.T, name string, recs ...*consensusproto.RawRecord) *consensusproto.RawRecord {
	var contents []*aclrecordproto.AclContentValue
	for _, rec := range recs {
		contents = append(contents, c.contents(t, rec)...)
	}
	return c.signed(t, name, contents...)
}

// contents is the content of the record
func (c *childSpace) contents(t *testing.T, raw *consensusproto.RawRecord) []*aclrecordproto.AclContentValue {
	rec := &consensusproto.Record{}
	require.NoError(t, rec.UnmarshalVT(raw.Payload))
	data := &aclrecordproto.AclData{}
	require.NoError(t, data.UnmarshalVT(rec.Data))
	return data.AclContent
}

// signed makes a record of the account with the contents on the head of the log, without the checks of
// the record builder
func (c *childSpace) signed(t *testing.T, name string, contents ...*aclrecordproto.AclContentValue) *consensusproto.RawRecord {
	data, err := (&aclrecordproto.AclData{AclContent: contents}).MarshalVT()
	require.NoError(t, err)
	identity, err := c.pub(name).Marshall()
	require.NoError(t, err)
	payload, err := (&consensusproto.Record{
		PrevId:    c.log[len(c.log)-1].Id,
		Identity:  identity,
		Data:      data,
		Timestamp: time.Now().Unix(),
	}).MarshalVT()
	require.NoError(t, err)
	signature, err := c.keys[name].SignKey.Sign(payload)
	require.NoError(t, err)
	return &consensusproto.RawRecord{Payload: payload, Signature: signature}
}

// newKeys makes the keys a record that changes the read key carries
func (c *childSpace) newKeys(t *testing.T) list.ReadKeyChangePayload {
	metadataKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	return list.ReadKeyChangePayload{MetadataKey: metadataKey, ReadKey: crypto.NewAES()}
}

func (c *childSpace) expectSent(rec *consensusproto.RawRecord) *consensusproto.RawRecordWithId {
	res := listtest.WrapAclRecord(rec)
	c.consCl.EXPECT().AddRecord(ctx, c.spaceId, rec).Return(res, nil)
	return res
}

// invite appends an invite of the owner to the log and returns its key
func (c *childSpace) invite(t *testing.T) crypto.PrivKey {
	inv, err := c.builder(t, "owner").BuildInvite()
	require.NoError(t, err)
	c.log = append(c.log, c.accept(t, inv.InviteRec))
	return inv.InviteKey
}

// requestJoin builds the request of the account to join through the invite
func (c *childSpace) requestJoin(t *testing.T, name string, inviteKey crypto.PrivKey) *consensusproto.RawRecord {
	rec, err := c.builder(t, name).BuildRequestJoin(list.RequestJoinPayload{InviteKey: inviteKey})
	require.NoError(t, err)
	return rec
}

// pendingJoin appends the request of "outsider" to join to the log and returns its id
func (c *childSpace) pendingJoin(t *testing.T) string {
	c.log = append(c.log, c.accept(t, c.requestJoin(t, "outsider", c.invite(t))))
	return c.log[len(c.log)-1].Id
}

var (
	removeMembersAuthority = list.ParentAuthority{RemoveMembers: true}
	changeOwnerAuthority   = list.ParentAuthority{ChangeOwner: true}
)

func failingAuthorizer() AddRecordOption {
	return WithParentAuthorizer(func(crypto.PubKey) (list.ParentAuthority, error) {
		return list.ParentAuthority{RemoveMembers: true, ChangeOwner: true}, errors.New("the parent acl is not available")
	})
}

// A record written on the authority of the parent is admitted only with an authorizer that gives its
// author that authority; nothing refused is sent to consensus.
func TestAclService_AddRecordOnParentAuthority(t *testing.T) {
	limits := Limits{ReadMembers: 10, WriteMembers: 10}
	ownershipChangeByOwner := func(c *childSpace, t *testing.T) *consensusproto.RawRecord {
		rec, err := c.builder(t, "owner").BuildOwnershipChange(list.OwnershipChangePayload{
			NewOwner:            c.pub("member"),
			OldOwnerPermissions: list.AclPermissionsAdmin,
		})
		require.NoError(t, err)
		return rec
	}
	for _, tc := range []struct {
		name     string
		record   func(c *childSpace, t *testing.T) *consensusproto.RawRecord
		opts     func(c *childSpace) []AddRecordOption
		admitted bool
	}{
		{"keyless removal without an authorizer", (*childSpace).removal, func(*childSpace) []AddRecordOption { return nil }, false},
		{"keyless removal with the authority to change the owner", (*childSpace).removal, func(c *childSpace) []AddRecordOption {
			return []AddRecordOption{c.grant("parent", changeOwnerAuthority)}
		}, false},
		{"keyless removal with a failing authorizer", (*childSpace).removal, func(*childSpace) []AddRecordOption {
			return []AddRecordOption{failingAuthorizer()}
		}, false},
		{"keyless removal with the authority to remove members", (*childSpace).removal, func(c *childSpace) []AddRecordOption {
			return []AddRecordOption{c.grant("parent", removeMembersAuthority)}
		}, true},
		{"ownership change by the parent without an authorizer", (*childSpace).ownershipChangeByParent, func(*childSpace) []AddRecordOption { return nil }, false},
		{"ownership change by the parent with the authority to remove members", (*childSpace).ownershipChangeByParent, func(c *childSpace) []AddRecordOption {
			return []AddRecordOption{c.grant("parent", removeMembersAuthority)}
		}, false},
		{"ownership change by the parent with a failing authorizer", (*childSpace).ownershipChangeByParent, func(*childSpace) []AddRecordOption {
			return []AddRecordOption{failingAuthorizer()}
		}, false},
		{"ownership change by the parent with the authority to change the owner", (*childSpace).ownershipChangeByParent, func(c *childSpace) []AddRecordOption {
			return []AddRecordOption{c.grant("parent", changeOwnerAuthority)}
		}, true},
		{"ownership change by the child's owner without an authorizer", ownershipChangeByOwner, func(*childSpace) []AddRecordOption { return nil }, true},
		{"ownership change by the child's owner with an authorizer", ownershipChangeByOwner, func(c *childSpace) []AddRecordOption {
			return []AddRecordOption{c.grant("parent", changeOwnerAuthority)}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChildSpace(t)
			c.watch(c.spaceId, c.log...)
			rec := tc.record(c, t)
			if !tc.admitted {
				_, err := c.AddRecord(ctx, c.spaceId, rec, limits, tc.opts(c)...)
				require.Error(t, err)
				return
			}
			want := c.expectSent(rec)
			res, err := c.AddRecord(ctx, c.spaceId, rec, limits, tc.opts(c)...)
			require.NoError(t, err)
			require.Equal(t, want, res)
		})
	}
}

func TestAclService_AddRecordAfterValid(t *testing.T) {
	limits := Limits{ReadMembers: 10, WriteMembers: 10}

	t.Run("it sees the state before and after the parent's ownership change", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		rec := c.ownershipChangeByParent(t)
		c.expectSent(rec)
		head := c.log[len(c.log)-1].Id
		var calls int
		_, err := c.AddRecord(ctx, c.spaceId, rec, limits, c.grant("parent", changeOwnerAuthority),
			WithAfterValid(func(before, after *list.AclState) error {
				calls++
				owner, err := before.OwnerPubKey()
				require.NoError(t, err)
				require.True(t, owner.Equals(c.pub("owner")))
				require.Equal(t, head, before.LastRecordId())
				require.Equal(t, list.AclPermissionsWriter, before.Permissions(c.pub("member")))

				owner, err = after.OwnerPubKey()
				require.NoError(t, err)
				require.True(t, owner.Equals(c.pub("member")))
				require.NotEqual(t, head, after.LastRecordId())
				require.Equal(t, list.AclPermissionsAdmin, after.Permissions(c.pub("owner")))
				require.True(t, after.Permissions(c.pub("parent")).NoPermissions())
				return nil
			}))
		require.NoError(t, err)
		require.Equal(t, 1, calls)

		// a record that comes back without the network's signature is not applied
		require.NoError(t, c.ReadState(ctx, c.spaceId, func(s *list.AclState) error {
			require.Equal(t, head, s.LastRecordId())
			require.True(t, s.Permissions(c.pub("owner")).IsOwner())
			return nil
		}))
	})

	t.Run("its error refuses the parent's ownership change", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		refusal := errors.New("refused")
		_, err := c.AddRecord(ctx, c.spaceId, c.ownershipChangeByParent(t), limits, c.grant("parent", changeOwnerAuthority),
			WithAfterValid(func(before, after *list.AclState) error { return refusal }))
		require.ErrorIs(t, err, refusal)
	})

	t.Run("it is not asked about a record the authority refuses", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		for _, opt := range []AddRecordOption{c.grant("parent", list.ParentAuthority{}), failingAuthorizer()} {
			_, err := c.AddRecord(ctx, c.spaceId, c.removal(t), limits, opt,
				WithAfterValid(func(before, after *list.AclState) error {
					t.Fatal("the check ran for a refused record")
					return nil
				}))
			require.Error(t, err)
		}
	})

	t.Run("the limits check runs with both options", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		add, err := c.builder(t, "owner").BuildAccountsAdd(list.AccountsAddPayload{Additions: []list.AccountAdd{
			{Identity: c.pub("outsider"), Permissions: list.AclPermissionsWriter},
		}})
		require.NoError(t, err)
		// the child has three members
		_, err = c.AddRecord(ctx, c.spaceId, add, Limits{ReadMembers: 3, WriteMembers: 3},
			c.grant("parent", list.ParentAuthority{RemoveMembers: true, ChangeOwner: true}),
			WithAfterValid(func(before, after *list.AclState) error {
				t.Fatal("the check ran for a record over the limits")
				return nil
			}))
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a removal is admitted in a child over its limits", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		rec := c.removal(t)
		c.expectSent(rec)
		_, err := c.AddRecord(ctx, c.spaceId, rec, Limits{ReadMembers: 2, WriteMembers: 2}, c.grant("parent", removeMembersAuthority))
		require.NoError(t, err)
	})
}

// Limits that allow no second member let no account, no invite and no request to join in, and admit the
// records that take members away, change the key or change the owner.
func TestAclService_AddRecordWithLimitsOfOneMember(t *testing.T) {
	limits := Limits{ReadMembers: 1, WriteMembers: 1}

	t.Run("an ownership change among the members is admitted", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "owner").BuildOwnershipChange(list.OwnershipChangePayload{
			NewOwner:            c.pub("member"),
			OldOwnerPermissions: list.AclPermissionsAdmin,
		})
		require.NoError(t, err)
		c.expectSent(rec)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.NoError(t, err)
	})

	t.Run("a member that takes the place of another is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		res, err := c.builder(t, "owner").BuildBatchRequest(list.BatchRequestPayload{
			Removals:  list.AccountRemovePayload{Identities: []crypto.PubKey{c.pub("other")}, Change: c.newKeys(t)},
			Additions: []list.AccountAdd{{Identity: c.pub("outsider"), Permissions: list.AclPermissionsWriter}},
		})
		require.NoError(t, err)
		_, err = c.AddRecord(ctx, c.spaceId, res.Rec, limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("an invite that takes the place of another is refused", func(t *testing.T) {
		c := newChildSpace(t)
		inv, err := c.builder(t, "owner").BuildInvite()
		require.NoError(t, err)
		c.log = append(c.log, c.accept(t, inv.InviteRec))
		c.watch(c.spaceId, c.log...)
		res, err := c.builder(t, "owner").BuildBatchRequest(list.BatchRequestPayload{
			InviteRevokes: []string{c.log[len(c.log)-1].Id},
			NewInvites:    []list.AclPermissions{list.AclPermissionsReader},
		})
		require.NoError(t, err)
		_, err = c.AddRecord(ctx, c.spaceId, res.Rec, limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a member added in the record that changes the owner is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		add, err := c.builder(t, "owner").BuildAccountsAdd(list.AccountsAddPayload{Additions: []list.AccountAdd{
			{Identity: c.pub("outsider"), Permissions: list.AclPermissionsWriter},
		}})
		require.NoError(t, err)
		change, err := c.builder(t, "owner").BuildOwnershipChange(list.OwnershipChangePayload{
			NewOwner:            c.pub("member"),
			OldOwnerPermissions: list.AclPermissionsAdmin,
		})
		require.NoError(t, err)
		_, err = c.AddRecord(ctx, c.spaceId, c.joined(t, "owner", add, change), limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a removal on the authority of the parent is admitted", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		rec := c.removal(t)
		c.expectSent(rec)
		_, err := c.AddRecord(ctx, c.spaceId, rec, limits, c.grant("parent", removeMembersAuthority))
		require.NoError(t, err)
	})

	t.Run("a removal by the owner is admitted", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "owner").BuildAccountRemove(list.AccountRemovePayload{
			Identities: []crypto.PubKey{c.pub("other")},
			Change:     c.newKeys(t),
		})
		require.NoError(t, err)
		c.expectSent(rec)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.NoError(t, err)
	})

	t.Run("a read key change is admitted", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "owner").BuildReadKeyChange(c.newKeys(t))
		require.NoError(t, err)
		c.expectSent(rec)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.NoError(t, err)
	})

	t.Run("an invite is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		inv, err := c.builder(t, "owner").BuildInvite()
		require.NoError(t, err)
		_, err = c.AddRecord(ctx, c.spaceId, inv.InviteRec, limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a new member is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		add, err := c.builder(t, "owner").BuildAccountsAdd(list.AccountsAddPayload{Additions: []list.AccountAdd{
			{Identity: c.pub("outsider"), Permissions: list.AclPermissionsReader},
		}})
		require.NoError(t, err)
		_, err = c.AddRecord(ctx, c.spaceId, add, limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a member added and left with no permissions next to a removal is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		res, err := c.builder(t, "owner").BuildBatchRequest(list.BatchRequestPayload{
			Removals:  list.AccountRemovePayload{Identities: []crypto.PubKey{c.pub("other")}, Change: c.newKeys(t)},
			Additions: []list.AccountAdd{{Identity: c.pub("outsider"), Permissions: list.AclPermissionsReader}},
			Changes:   []list.PermissionChangePayload{{Identity: c.pub("outsider"), Permissions: list.AclPermissionsNone}},
		})
		require.NoError(t, err)
		// as the record of an ordinary space, and of a child space, which comes with an authorizer
		for _, opts := range [][]AddRecordOption{nil, {c.grant("parent", removeMembersAuthority)}} {
			_, err = c.AddRecord(ctx, c.spaceId, res.Rec, limits, opts...)
			require.ErrorIs(t, err, ErrLimitExceed)
		}
	})

	t.Run("a member added and left with no permissions is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		add, err := c.builder(t, "owner").BuildAccountsAdd(list.AccountsAddPayload{Additions: []list.AccountAdd{
			{Identity: c.pub("outsider"), Permissions: list.AclPermissionsReader},
		}})
		require.NoError(t, err)
		identity, err := c.pub("outsider").Marshall()
		require.NoError(t, err)
		change := &aclrecordproto.AclContentValue{Value: &aclrecordproto.AclContentValue_PermissionChange{
			PermissionChange: &aclrecordproto.AclAccountPermissionChange{
				Identity:    identity,
				Permissions: aclrecordproto.AclUserPermissions_None,
			},
		}}
		_, err = c.AddRecord(ctx, c.spaceId, c.signed(t, "owner", append(c.contents(t, add), change)...), limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a member added and removed in one record is refused", func(t *testing.T) {
		c := newChildSpace(t)
		c.watch(c.spaceId, c.log...)
		add, err := c.builder(t, "owner").BuildAccountsAdd(list.AccountsAddPayload{Additions: []list.AccountAdd{
			{Identity: c.pub("outsider"), Permissions: list.AclPermissionsReader},
		}})
		require.NoError(t, err)
		rotation, err := c.builder(t, "owner").BuildReadKeyChange(c.newKeys(t))
		require.NoError(t, err)
		identity, err := c.pub("outsider").Marshall()
		require.NoError(t, err)
		removal := &aclrecordproto.AclContentValue{Value: &aclrecordproto.AclContentValue_AccountRemove{
			AccountRemove: &aclrecordproto.AclAccountRemove{
				Identities:    [][]byte{identity},
				ReadKeyChange: c.contents(t, rotation)[0].GetReadKeyChange(),
			},
		}}
		_, err = c.AddRecord(ctx, c.spaceId, c.signed(t, "owner", append(c.contents(t, add), removal)...), limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a request to join accepted with no permissions is refused", func(t *testing.T) {
		c := newChildSpace(t)
		requestId := c.pendingJoin(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "owner").BuildRequestAccept(list.RequestAcceptPayload{
			RequestRecordId: requestId,
			Permissions:     list.AclPermissionsNone,
		})
		require.NoError(t, err)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a change of a member's permissions next to a removal is admitted", func(t *testing.T) {
		for _, perms := range []list.AclPermissions{list.AclPermissionsReader, list.AclPermissionsNone} {
			c := newChildSpace(t)
			c.watch(c.spaceId, c.log...)
			res, err := c.builder(t, "owner").BuildBatchRequest(list.BatchRequestPayload{
				Removals: list.AccountRemovePayload{Identities: []crypto.PubKey{c.pub("other")}, Change: c.newKeys(t)},
				Changes:  []list.PermissionChangePayload{{Identity: c.pub("member"), Permissions: perms}},
			})
			require.NoError(t, err)
			c.expectSent(res.Rec)
			_, err = c.AddRecord(ctx, c.spaceId, res.Rec, limits)
			require.NoError(t, err)
		}
	})

	t.Run("a request to join through an invite of the child is refused", func(t *testing.T) {
		c := newChildSpace(t)
		inviteKey := c.invite(t)
		c.watch(c.spaceId, c.log...)
		_, err := c.AddRecord(ctx, c.spaceId, c.requestJoin(t, "outsider", inviteKey), limits)
		require.ErrorIs(t, err, ErrLimitExceed)
	})

	t.Run("a request to leave is admitted next to a pending request to join", func(t *testing.T) {
		c := newChildSpace(t)
		c.pendingJoin(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "member").BuildRequestRemove()
		require.NoError(t, err)
		c.expectSent(rec)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.NoError(t, err)
	})

	t.Run("a decline of a request to join is admitted", func(t *testing.T) {
		c := newChildSpace(t)
		requestId := c.pendingJoin(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "owner").BuildRequestDecline(requestId)
		require.NoError(t, err)
		c.expectSent(rec)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.NoError(t, err)
	})

	t.Run("a cancel of a request to join is admitted", func(t *testing.T) {
		c := newChildSpace(t)
		requestId := c.pendingJoin(t)
		c.watch(c.spaceId, c.log...)
		rec, err := c.builder(t, "outsider").BuildRequestCancel(requestId)
		require.NoError(t, err)
		c.expectSent(rec)
		_, err = c.AddRecord(ctx, c.spaceId, rec, limits)
		require.NoError(t, err)
	})
}

// The service loads a log that holds records written on the authority of the parent, and ingests more
// of them as consensus delivers them, without an authorizer.
func TestAclService_ChildLogWithParentRecords(t *testing.T) {
	for name, hasNetworkId := range map[string]bool{"on a network": true, "without a network id": false} {
		t.Run(name, func(t *testing.T) {
			testChildLogWithParentRecords(t, newChildSpaceOf(t, newFixtureOfNetwork(t, hasNetworkId)))
		})
	}
}

func testChildLogWithParentRecords(t *testing.T, c *childSpace) {
	c.log = append(c.log, c.accept(t, c.ownershipChangeByParent(t)))

	watchers := make(chan consensusclient.Watcher, 1)
	c.consCl.EXPECT().Watch(c.spaceId, gomock.Any()).DoAndReturn(func(spaceId string, w consensusclient.Watcher) error {
		recs := slices.Clone(c.log)
		slices.Reverse(recs)
		go func() {
			w.AddConsensusRecords(recs)
			watchers <- w
		}()
		return nil
	})
	c.consCl.EXPECT().UnWatch(c.spaceId)

	owner, err := c.OwnerPubKey(ctx, c.spaceId)
	require.NoError(t, err)
	require.True(t, owner.Equals(c.pub("member")))
	perms, err := c.Permissions(ctx, c.pub("owner"), c.spaceId)
	require.NoError(t, err)
	require.Equal(t, list.AclPermissionsAdmin, perms)
	watcher := <-watchers

	removal := c.accept(t, c.removal(t))
	c.log = append(c.log, removal)
	watcher.AddConsensusRecords([]*consensusproto.RawRecordWithId{removal})
	require.NoError(t, c.ReadState(ctx, c.spaceId, func(s *list.AclState) error {
		require.Equal(t, removal.Id, s.LastRecordId())
		require.True(t, s.Permissions(c.pub("other")).NoPermissions())
		require.True(t, s.RotationPending())
		return nil
	}))

	rotation, err := c.builder(t, "member").BuildReadKeyChange(list.ReadKeyChangePayload{
		MetadataKey: newMetadataKey(t),
		ReadKey:     crypto.NewAES(),
	})
	require.NoError(t, err)
	rotationWithId := c.accept(t, rotation)
	watcher.AddConsensusRecords([]*consensusproto.RawRecordWithId{rotationWithId})
	require.NoError(t, c.ReadState(ctx, c.spaceId, func(s *list.AclState) error {
		require.Equal(t, rotationWithId.Id, s.LastRecordId())
		require.False(t, s.RotationPending())
		return nil
	}))
}

func newMetadataKey(t *testing.T) crypto.PrivKey {
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	return key
}
