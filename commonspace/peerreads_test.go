package commonspace

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/objecttreebuilder"
	"github.com/anyproto/any-sync/commonspace/spacepayloads"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/util/crypto"
)

// askedGate is a push gate that refuses every peer and counts what it is asked.
type askedGate struct {
	asked atomic.Int32
}

func (g *askedGate) Init(*app.App) error {
	return nil
}

func (g *askedGate) Name() string {
	return syncdeps.CNamePushGate
}

func (g *askedGate) AllowPush(string, string) bool {
	g.asked.Add(1)
	return false
}

func (g *askedGate) PushFailed(string, string, error) {}

func TestSpace_PeerReads(t *testing.T) {
	ctx := context.Background()
	// newSpace returns a space of an app that has comps
	newSpace := func(t *testing.T, comps ...app.Component) (*spaceFixture, *space) {
		fx := newFixture(t, comps...)
		acc := fx.account.Account()
		metaKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		id, err := fx.spaceService.CreateSpace(ctx, spacepayloads.SpaceCreatePayload{
			SigningKey:     acc.SignKey,
			SpaceType:      "type",
			ReadKey:        crypto.NewAES(),
			MetadataKey:    metaKey,
			ReplicationKey: 10,
			MasterKey:      acc.PeerKey,
		})
		require.NoError(t, err)
		spc, err := fx.spaceService.NewSpace(ctx, id, mockDeps())
		require.NoError(t, err)
		fx.treeManager.space = spc
		require.NoError(t, spc.Init(ctx))
		close(fx.treeManager.waitLoad)
		return fx, spc.(*space)
	}
	// putTree puts a new tree into the space
	putTree := func(t *testing.T, fx *spaceFixture, spc *space) objecttree.ObjectTree {
		doc, err := spc.TreeBuilder().CreateTree(ctx, objecttree.ObjectTreeCreatePayload{
			PrivKey:    fx.account.Account().SignKey,
			ChangeType: "some",
			SpaceId:    spc.Id(),
			Seed:       []byte("seed"),
		})
		require.NoError(t, err)
		tr, err := spc.TreeBuilder().PutTree(ctx, doc, nil)
		require.NoError(t, err)
		return tr
	}
	// answered makes the tree get a response of a peer at the heads of the tree
	answered := func(t *testing.T, tr objecttree.ObjectTree) {
		handler, ok := tr.(syncdeps.ObjectSyncHandler)
		require.True(t, ok)
		require.NoError(t, handler.HandleResponse(ctx, "peerId", tr.Id(), &response.Response{Heads: tr.Heads()}))
	}

	t.Run("a space of an account with a push gate keeps what is read from the peers, for its trees too", func(t *testing.T) {
		gate := &askedGate{}
		fx, spc := newSpace(t, gate)
		defer fx.app.Close(ctx)
		reads, ok := spc.app.Component(syncdeps.CNamePeerReads).(syncdeps.PeerReads)
		require.True(t, ok)
		require.NotNil(t, reads)

		// a tree asks the gate about the peer of a response only when it has the reads
		put := putTree(t, fx, spc)
		asked := gate.asked.Load()
		answered(t, put)
		require.Greater(t, gate.asked.Load(), asked, "a tree that is put")

		built, err := spc.TreeBuilder().BuildTree(ctx, put.Id(), objecttreebuilder.BuildTreeOpts{})
		require.NoError(t, err)
		asked = gate.asked.Load()
		answered(t, built)
		assert.Greater(t, gate.asked.Load(), asked, "a tree that is built")
	})

	t.Run("a space of an account without a push gate keeps nothing", func(t *testing.T) {
		fx, spc := newSpace(t)
		defer fx.app.Close(ctx)
		assert.Nil(t, spc.app.Component(syncdeps.CNamePeerReads))
		answered(t, putTree(t, fx, spc))
	})
}
