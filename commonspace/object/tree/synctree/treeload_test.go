package synctree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/response"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
)

// countValidator counts the calls of the default validator.
func countValidator(fx *loadFixture) *int {
	calls := new(int)
	fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
		*calls++
		return objecttree.ValidateRawTreeDefault(payload, storageCreator, aclList)
	}
	return calls
}

func garbageChanges(batch int, resp *response.Response) {
	resp.Changes = []*treechangeproto.RawTreeChangeWithId{{Id: "garbage", RawChange: []byte("garbage")}}
}

func TestTreeRemoteGetter_Candidates(t *testing.T) {
	t.Run("first lacks the space, second has the tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("the stream of the first breaks before a batch, the second has the tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("a", errStreamDropped)
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("a tree in storage asks nobody", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.storage.putTree(t, fx, loadChanges)

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Empty(t, fx.client.asked)
	})
	t.Run("all lack the tree: the error of the first", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b", "c")
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.lacks("b", syncdeps.ErrPeerWriteDenied)
		fx.lacks("c", errStreamDropped)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacesyncproto.ErrSpaceMissing)
		assert.Equal(t, []string{"a", "b", "c"}, fx.client.askedPeers())

		fx = newLoadFixture(t, "a", "b")
		fx.lacks("a", syncdeps.ErrPeerWriteDenied)
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)
		_, _, err = fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, syncdeps.ErrPeerWriteDenied)
	})
	t.Run("a named peer is the only one asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)
		fx.has("a", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "b"))
		require.ErrorIs(t, err, spacesyncproto.ErrSpaceMissing)
		assert.Equal(t, []string{"b"}, fx.client.askedPeers())

		st, peerId, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "a"))
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
	})
	t.Run("no peer in the context: an unknown tree after two reads of the storage", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		reads := &loadReads{loadStorage: fx.storage}
		fx.getter.deps.SpaceStorage = reads

		_, _, err := fx.getter.getTree(context.Background())
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		assert.Empty(t, fx.client.asked)
		// the lookup of the tree and the check of its deletion, as before the candidates
		assert.Equal(t, 1, reads.trees)
		assert.Equal(t, 1, reads.entries)
	})
	t.Run("no peer in the context and a deleted tree: the error of a deleted tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.storage.markDeleted(t, fx.treeId)

		_, _, err := fx.getter.getTree(context.Background())
		require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
	})
	// a read the caller interrupts ends with no entry, or with an error of the store
	for name, readErr := range map[string]error{
		"after the check of deletion":           anystore.ErrDocNotFound,
		"while the check of deletion reads":     anystore.ErrDBIsClosed,
		"while the check reads, with any error": errors.New("read interrupted"),
	} {
		t.Run("no peer in the context and the caller is done "+name+": its error", func(t *testing.T) {
			fx := newLoadFixture(t, "a")
			ctx, cancel := context.WithCancel(context.Background())
			heads := &loadHeadCalls{loadStorage: fx.storage, onGetEntry: func(int) error {
				cancel()
				return readErr
			}}
			fx.getter.deps.SpaceStorage = heads

			_, _, err := fx.getter.getTree(ctx)
			require.Equal(t, context.Canceled, err)
			assert.Equal(t, 1, heads.calls)
		})
	}
	t.Run("the check of deletion fails and the caller waits: the error of the storage", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.getter.deps.SpaceStorage = &loadHeadCalls{loadStorage: fx.storage, onGetEntry: func(int) error {
			return anystore.ErrDBIsClosed
		}}

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, anystore.ErrDBIsClosed, err)
		assert.Empty(t, fx.client.asked)
	})
	t.Run("a candidate ends its stream with nothing and the tree is stored meanwhile: the stored tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.answer("a", func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			return nil
		})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
	})
	t.Run("the peers are looked for without a peer in the context: a tree stored meanwhile", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		// the error of an app's look for peers is not the lack of a peer in the load's context
		fx.getter.deps.PeerGetter = loadPeersFunc(func(ctx context.Context) ([]peer.Peer, error) {
			fx.storage.putTree(t, fx, loadChanges)
			return nil, peer.ErrPeerIdNotFoundInContext
		})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
	})
	t.Run("the peers are looked for without a peer in the context, nothing stored: that error", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.getter.deps.PeerGetter = loadPeersFunc(func(ctx context.Context) ([]peer.Peer, error) {
			return nil, peer.ErrPeerIdNotFoundInContext
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, peer.ErrPeerIdNotFoundInContext, err)
	})
	t.Run("every candidate ends its stream with no error and gives nothing: no tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		for _, peerId := range []string{"a", "b"} {
			fx.answer(peerId, func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
				return nil
			})
		}

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, io.EOF)
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("the first candidate gives nothing with no error, the next lacks the tree: no tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.answer("a", func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
			return nil
		})
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestTreeRemoteGetter_GateOrder(t *testing.T) {
	t.Run("a refused peer is asked after one that has the tree", func(t *testing.T) {
		fx := newLoadFixture(t, "node", "device")
		fx.refuse("node")
		fx.lacks("node", spacesyncproto.ErrSpaceMissing)
		fx.has("device", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "device", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"device"}, fx.client.askedPeers())
	})
	t.Run("a refused peer that has the tree is asked after one that lacks it", func(t *testing.T) {
		fx := newLoadFixture(t, "node", "device")
		fx.refuse("node")
		fx.has("node", loadServe{count: loadChanges})
		fx.lacks("device", spacesyncproto.ErrSpaceMissing)

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "node", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"device", "node"}, fx.client.askedPeers())
	})
	t.Run("each group keeps the order of the peers", func(t *testing.T) {
		fx := newLoadFixture(t, "node1", "device1", "node2", "device2", "node3")
		gate := fx.refuse("node3", "node1", "node2")
		for _, peerId := range []string{"node1", "device1", "node2", "device2", "node3"} {
			fx.lacks(peerId, spacesyncproto.ErrSpaceMissing)
		}

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacesyncproto.ErrSpaceMissing)
		assert.Equal(t, []string{"device1", "device2", "node1", "node2", "node3"}, fx.client.askedPeers())
		assert.Equal(t, []string{"node1", "device1", "node2", "device2", "node3"}, gate.asked)
	})
	t.Run("a gate that refuses nobody: the order of the peers", func(t *testing.T) {
		fx := newLoadFixture(t, "node", "device")
		fx.refuse()
		fx.lacks("node", spacesyncproto.ErrSpaceMissing)
		fx.has("device", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, []string{"node", "device"}, fx.client.askedPeers())
	})
	t.Run("no gate: the order of the peers", func(t *testing.T) {
		fx := newLoadFixture(t, "node", "device")
		fx.has("node", loadServe{count: loadChanges})
		fx.has("device", loadServe{count: loadChanges})

		_, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "node", peerId)
		assert.Equal(t, []string{"node"}, fx.client.askedPeers())
	})
	t.Run("a named peer is asked though it is refused", func(t *testing.T) {
		fx := newLoadFixture(t, "device", "node")
		gate := fx.refuse("node")
		fx.has("node", loadServe{count: loadChanges})
		fx.has("device", loadServe{count: loadChanges})

		_, peerId, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "node"))
		require.NoError(t, err)
		assert.Equal(t, "node", peerId)
		assert.Equal(t, []string{"node"}, fx.client.askedPeers())
		assert.Empty(t, gate.asked)
	})
	for name, tc := range map[string]struct {
		answer func(fx *loadFixture, peerId string)
		check  func(t *testing.T, err error)
	}{
		"lacks the space": {
			answer: func(fx *loadFixture, peerId string) { fx.lacks(peerId, spacesyncproto.ErrSpaceMissing) },
			check:  func(t *testing.T, err error) { require.ErrorIs(t, err, spacesyncproto.ErrSpaceMissing) },
		},
		"drops the stream": {
			answer: func(fx *loadFixture, peerId string) { fx.lacks(peerId, errStreamDropped) },
			check:  func(t *testing.T, err error) { require.ErrorIs(t, err, errStreamDropped) },
		},
		"gives a bad root": {
			answer: func(fx *loadFixture, peerId string) {
				fx.has(peerId, loadServe{count: loadChanges, change: func(batch int, resp *response.Response) {
					resp.Root = nil
				}})
			},
			check: func(t *testing.T, err error) { require.ErrorIs(t, err, errBadRoot) },
		},
	} {
		t.Run("nobody has the tree and the first of the peers, refused, "+name+": its error", func(t *testing.T) {
			fx := newLoadFixture(t, "node", "device1", "device2")
			fx.refuse("node")
			tc.answer(fx, "node")
			fx.lacks("device1", syncdeps.ErrPeerWriteDenied)
			fx.lacks("device2", io.EOF)

			_, _, err := fx.getter.getTree(fx.responsibleCtx())
			tc.check(t, err)
			assert.Equal(t, []string{"device1", "device2", "node"}, fx.client.askedPeers())
			_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
			require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		})
	}
}

func TestTreeRemoteGetter_Root(t *testing.T) {
	for name, change := range map[string]func(batch int, resp *response.Response){
		"no root": func(batch int, resp *response.Response) {
			resp.Root = nil
		},
		"root of another tree": func(batch int, resp *response.Response) {
			resp.Root = &treechangeproto.RawTreeChangeWithId{Id: "other", RawChange: resp.Root.RawChange}
		},
		"root that is not what its id says": func(batch int, resp *response.Response) {
			resp.Root = &treechangeproto.RawTreeChangeWithId{Id: resp.Root.Id, RawChange: []byte("forged")}
		},
	} {
		t.Run(name+": the next candidate is asked", func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b")
			validated := countValidator(fx)
			fx.has("a", loadServe{count: loadChanges, change: change})
			fx.has("b", loadServe{count: loadChanges})

			st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
			require.NoError(t, err)
			assert.Equal(t, "b", peerId)
			assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
			assert.Equal(t, 1, *validated)
		})
	}
	t.Run("all give a bad root: the error of the first, nothing stored", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, change: func(batch int, resp *response.Response) {
			resp.Root = nil
		}})
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Error(t, err)
		require.NotErrorIs(t, err, spacesyncproto.ErrSpaceMissing)
		_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
	})
}

func TestTreeRemoteGetter_Validator(t *testing.T) {
	errRejected := errors.New("rejected")
	t.Run("an error of the validator that wraps the lack of a peer in a context is returned as it is", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		errWrapped := fmt.Errorf("validate: %w", peer.ErrPeerIdNotFoundInContext)
		fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
			return nil, errWrapped
		}
		fx.has("a", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, errWrapped, err)
	})
	for name, probe := range map[string]bool{"full request": false, "probe": true} {
		t.Run(name+": an error after a good root ends the load", func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b", "c")
			fx.getter.deps.Probe = probe
			fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
				return nil, errRejected
			}
			fx.lacks("a", spacesyncproto.ErrSpaceMissing)
			fx.has("b", loadServe{count: loadChanges})
			fx.has("c", loadServe{count: loadChanges})

			_, _, err := fx.getter.getTree(fx.responsibleCtx())
			require.Equal(t, errRejected, err)
			assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
			assert.Equal(t, probe, fx.client.asked[1].probe)
		})
	}
	t.Run("the error stays when the tree is stored meanwhile", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
			fx.storage.putTree(t, fx, loadChanges)
			return nil, errRejected
		}
		fx.has("a", loadServe{count: loadChanges})
		fx.has("b", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, errRejected, err)
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
	})
}

func TestTreeRemoteGetter_StoredMeanwhile(t *testing.T) {
	t.Run("the validator finds the tree stored: the stored tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: 1, before: func() {
			fx.storage.putTree(t, fx, loadChanges)
		}})
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
	})
	t.Run("the validator finds the tree stored and deleted", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, before: func() {
			fx.storage.putTree(t, fx, loadChanges)
			fx.storage.markDeleted(t, fx.treeId)
		}})
		fx.has("b", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, loadChanges)
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
	})
	t.Run("stored while every candidate lacks it: the stored tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.answer("b", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			return spacesyncproto.ErrSpaceMissing
		})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
	})
	t.Run("stored while the named peer lacks it: the stored tree", func(t *testing.T) {
		fx := newLoadFixture(t)
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			return spacesyncproto.ErrSpaceMissing
		})

		st, peerId, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "a"))
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
	})
	t.Run("deleted while a candidate lacks it, then one has the tree: refused without storing", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})
		fx.has("b", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
		_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
		assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		assert.Equal(t, headstorage.DeletedStatusQueued, fx.deletedStatus())
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("deleted while every candidate lacks it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.answer("b", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
	})
}

func TestTreeRemoteGetter_FirstCheck(t *testing.T) {
	// a deleter that waits for the load takes ErrTreeStorageAlreadyDeleted for nothing stored
	for name, ctx := range map[string]context.Context{
		"no peer in the context": context.Background(),
		"responsible peers":      peer.CtxWithPeerId(context.Background(), peer.CtxResponsiblePeers),
	} {
		t.Run(name+": a child of a deleted tree stored between the lookup and the check of deletion", func(t *testing.T) {
			fx := newLoadFixture(t, "a")
			fx.asChildOfDeleted()
			// the storage takes the root of the child and marks it queued in one write
			fx.getter.deps.SpaceStorage = &loadStoredAfterMiss{loadStorage: fx.storage, store: func() {
				fx.storage.putTree(t, fx, loadChanges)
			}}
			fx.has("a", loadServe{count: loadChanges})

			_, _, err := fx.getter.getTree(ctx)
			requireDeletedWhileStored(t, fx, err, loadChanges)
			assert.Empty(t, fx.client.asked)
		})
		t.Run(name+": a deleted tree with nothing stored: the error of a deleted tree", func(t *testing.T) {
			fx := newLoadFixture(t, "a")
			fx.storage.markDeleted(t, fx.treeId)
			reads := &loadReads{loadStorage: fx.storage}
			fx.getter.deps.SpaceStorage = reads

			_, _, err := fx.getter.getTree(ctx)
			require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
			assert.Empty(t, fx.client.asked)
			// the lookup, the check, and the lookup that confirms nothing is stored
			assert.Equal(t, 2, reads.trees)
			assert.Equal(t, 1, reads.entries)
		})
		t.Run(name+": the storage fails where it confirms a deleted tree: its error", func(t *testing.T) {
			fx := newLoadFixture(t, "a")
			fx.storage.markDeleted(t, fx.treeId)
			errStorage := errors.New("storage failed")
			fx.getter.deps.SpaceStorage = &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
				if call == 2 {
					return errStorage
				}
				return nil
			}}

			_, _, err := fx.getter.getTree(ctx)
			require.Equal(t, errStorage, err)
		})
	}
}

func TestTreeRemoteGetter_LastLookup(t *testing.T) {
	errStorage := errors.New("storage failed")
	// the lookups of a load that asks peers: the first, the one after its mark, the last
	const lastLookup = 3
	t.Run("a child of a deleted tree stored between the check of deletion and the lookup: not a success", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.asChildOfDeleted()
		// the storage takes the root of the child and marks it queued in one write
		fx.getter.deps.SpaceStorage = &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
			if call == lastLookup {
				fx.storage.putTree(t, fx, loadChanges)
			}
			return nil
		}}
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, loadChanges)
	})
	t.Run("the storage fails: its error", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.getter.deps.SpaceStorage = &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
			if call == lastLookup {
				return errStorage
			}
			return nil
		}}
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, errStorage, err)
		assert.Len(t, fx.client.asked, 1)
	})
	t.Run("the storage fails and the tree is deleted: the error of the storage", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.getter.deps.SpaceStorage = &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
			if call == lastLookup {
				return errStorage
			}
			return nil
		}}
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, errStorage, err)
		assert.Len(t, fx.client.asked, 1)
	})
	t.Run("the caller cancels: its error", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		ctx, cancel := context.WithCancel(fx.responsibleCtx())
		fx.getter.deps.SpaceStorage = &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
			if call == lastLookup {
				cancel()
				return fmt.Errorf("failed to get head entry: %w", ctx.Err())
			}
			return nil
		}}
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(ctx)
		require.Equal(t, context.Canceled, err)
		assert.Len(t, fx.client.asked, 1)
	})
}

func TestTreeRemoteGetter_Cancel(t *testing.T) {
	t.Run("the caller cancels while the candidates are looked for: its error, not a tree stored meanwhile", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		ctx, cancel := context.WithCancel(fx.responsibleCtx())
		fx.getter.deps.PeerGetter = loadPeersFunc(func(ctx context.Context) ([]peer.Peer, error) {
			fx.storage.putTree(t, fx, loadChanges)
			cancel()
			// the error of the look for peers is its own: the load must see the caller left
			return nil, net.ErrUnableToConnect
		})
		reads := &loadReads{loadStorage: fx.storage}
		fx.getter.deps.SpaceStorage = reads

		st, _, err := fx.getter.getTree(ctx)
		require.Equal(t, context.Canceled, err)
		assert.Nil(t, st)
		// the first lookup and the one after the mark, both before the candidates
		assert.Equal(t, 2, reads.trees)
	})
	t.Run("the candidates are not found and the caller waits: a tree stored meanwhile", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.getter.deps.PeerGetter = loadPeersFunc(func(ctx context.Context) ([]peer.Peer, error) {
			fx.storage.putTree(t, fx, loadChanges)
			return nil, errors.New("no peer is connected")
		})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
	})
	t.Run("a silent first candidate is waited for as long as the caller waits", func(t *testing.T) {
		// a clock that moves only while nothing else can: the wait is the caller's 20 s
		synctest.Test(t, func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b")
			fx.silent("a")
			fx.has("b", loadServe{count: loadChanges})
			ctx, cancel := context.WithTimeout(fx.responsibleCtx(), 20*time.Second)
			defer cancel()

			start := time.Now()
			_, _, err := fx.getter.getTree(ctx)
			require.Equal(t, context.DeadlineExceeded, err)
			assert.Equal(t, 20*time.Second, time.Since(start))
			assert.Equal(t, []string{"a"}, fx.client.askedPeers())
		})
	})
	t.Run("the caller cancels while the last check of a part reads the storage: its error", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		ctx, cancel := context.WithCancel(fx.responsibleCtx())
		fx.getter.deps.SpaceStorage = &loadHeadCalls{loadStorage: fx.storage, onGetEntry: func(call int) error {
			// the checks of deletion: the first, the one after the mark, the last
			if call == 3 {
				cancel()
				return anystore.ErrDBIsClosed
			}
			return nil
		}}
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(ctx)
		require.Equal(t, context.Canceled, err)
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("the caller cancels: its error, nobody else asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		ctx, cancel := context.WithCancel(fx.responsibleCtx())
		fx.answer("a", func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
			cancel()
			return spacesyncproto.ErrSpaceMissing
		})
		fx.has("b", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(ctx)
		require.Equal(t, context.Canceled, err)
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
	})
	t.Run("the caller cancels after a part is stored: its error", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		ctx, cancel := context.WithCancel(fx.responsibleCtx())
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.answer("b", func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
			cancel()
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(ctx)
		require.Equal(t, context.Canceled, err)
	})
	t.Run("the caller cancels while the tree is stored meanwhile: its error", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		ctx, cancel := context.WithCancel(fx.responsibleCtx())
		fx.answer("a", func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			cancel()
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(ctx)
		require.Equal(t, context.Canceled, err)
	})
}

func TestTreeRemoteGetter_MidStream(t *testing.T) {
	t.Run("a drop after the first batch, then a peer that ends the stream with no response: the part", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.lacks("b", io.EOF)

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, fx.head(1), fx.headsOf(st))
		require.Len(t, fx.client.asked, 2)
		assert.Nil(t, fx.client.asked[0].heads)
		assert.Equal(t, fx.head(1), fx.client.asked[1].heads)
	})
	for name, count := range map[string]int{"is behind": 1, "is at the same heads": 2} {
		t.Run("a drop after two batches, then a peer that "+name+": the part", func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b")
			fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
			fx.has("b", loadServe{count: count})

			st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
			require.NoError(t, err)
			assert.Equal(t, "a", peerId)
			assert.Equal(t, fx.head(2), fx.headsOf(st))
			assert.Equal(t, fx.head(2), fx.client.asked[1].heads)
		})
	}
	for name, count := range map[string]int{"is behind": 1, "is at the same heads": 2} {
		t.Run("a drop, then a peer that "+name+", then a peer that has the tree: all of it", func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b", "c")
			fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
			fx.has("b", loadServe{count: count})
			fx.has("c", loadServe{count: loadChanges})

			st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
			require.NoError(t, err)
			assert.Equal(t, "c", peerId)
			assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
			assert.Equal(t, []string{"a", "b", "c"}, fx.client.askedPeers())
		})
	}
	t.Run("a drop, then a peer that is at the same heads, deleted meanwhile: no part of a deleted tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.has("b", loadServe{count: 2, before: func() {
			fx.storage.markDeleted(t, fx.treeId)
		}})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, 2)
	})
	t.Run("a drop, then a peer that has the rest, deleted meanwhile: the tree, as from one stream", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.has("b", loadServe{count: loadChanges, before: func() {
			fx.storage.markDeleted(t, fx.treeId)
		}})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, headstorage.DeletedStatusQueued, fx.deletedStatus())
	})
	t.Run("a peer at the same heads does not write over heads stored meanwhile", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.has("b", loadServe{count: 2, before: func() {
			st, err := fx.storage.TreeStorage(context.Background(), fx.treeId)
			require.NoError(t, err)
			other, err := objecttree.BuildObjectTree(st, fx.acl)
			require.NoError(t, err)
			other.Lock()
			defer other.Unlock()
			_, err = other.AddRawChanges(context.Background(), objecttree.RawChangesPayload{
				NewHeads:   fx.head(loadChanges),
				RawChanges: fx.changes[2:],
			})
			require.NoError(t, err)
		}})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		stored, err := fx.storage.TreeStorage(context.Background(), fx.treeId)
		require.NoError(t, err)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(stored))
	})
	t.Run("a drop past a snapshot, then a peer that is behind it: the part, of the first", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.makeChanges(1)
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.has("b", loadServe{count: 1})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, fx.head(2), fx.headsOf(st))
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("a drop after the first batch, then a peer that has the tree: all of it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		validated := countValidator(fx)
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, fx.head(1), fx.client.asked[1].heads)
		assert.Equal(t, 1, *validated)
	})
	for name, change := range map[string]func(batch int, resp *response.Response){
		"changes that do not apply": garbageChanges,
		"a bad root": func(batch int, resp *response.Response) {
			resp.Root = &treechangeproto.RawTreeChangeWithId{Id: resp.Root.Id, RawChange: []byte("forged")}
		},
	} {
		t.Run("a drop, then "+name+": the part", func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b")
			fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
			fx.has("b", loadServe{count: loadChanges, change: change})

			st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
			require.NoError(t, err)
			assert.Equal(t, "a", peerId)
			assert.Equal(t, fx.head(1), fx.headsOf(st))

			stored, err := fx.storage.TreeStorage(context.Background(), fx.treeId)
			require.NoError(t, err)
			tree, err := objecttree.BuildObjectTree(stored, fx.acl)
			require.NoError(t, err)
			assert.Equal(t, fx.head(1), tree.Heads())
		})
		t.Run("a drop, then "+name+", then a peer that has the tree: all of it", func(t *testing.T) {
			fx := newLoadFixture(t, "a", "b", "c")
			fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
			fx.has("b", loadServe{count: loadChanges, change: change})
			fx.has("c", loadServe{count: loadChanges})

			st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
			require.NoError(t, err)
			assert.Equal(t, "c", peerId)
			assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		})
	}
	t.Run("a drop, then a peer that gives the rest: the next one is not asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b", "c")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges})
		fx.lacks("c", spacesyncproto.ErrSpaceMissing)

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("two drops past a snapshot: the next is asked from where the second left the tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b", "c")
		fx.makeChanges(1)
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges, dropAfter: 1})
		fx.lacks("c", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		require.Len(t, fx.client.asked, 3)
		for i, count := range []int{1, 2} {
			at := newLoadStorage(t).putTree(t, fx, count)
			path, err := at.SnapshotPath()
			require.NoError(t, err)
			assert.Equal(t, fx.head(count), fx.client.asked[i+1].heads)
			assert.Equal(t, path, fx.client.asked[i+1].snapshotPath)
		}
		assert.NotEqual(t, fx.client.asked[1].snapshotPath, fx.client.asked[2].snapshotPath)
	})
	t.Run("two drops: what both gave", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b", "c")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges, dropAfter: 1})
		fx.lacks("c", spacesyncproto.ErrSpaceMissing)

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(2), fx.headsOf(st))
	})
	t.Run("a named peer drops after the first batch: the part", func(t *testing.T) {
		fx := newLoadFixture(t)
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})

		st, peerId, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "a"))
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, fx.head(1), fx.headsOf(st))
	})
	t.Run("deleted after a part is stored", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.answer("b", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, 1)
	})
}

// A peer whose first change fills a response batch sends the root alone first. The root is
// held until the next response of that peer, or the end of its stream.
func TestTreeRemoteGetter_HeldRoot(t *testing.T) {
	// batches reports what a peer that has all of the tree sends: the root, then a change each
	batches := func(t *testing.T, fx *loadFixture, peerId string) *[]int {
		var sizes []int
		fx.has(peerId, loadServe{count: loadChanges, change: func(batch int, resp *response.Response) {
			sizes = append(sizes, len(resp.Changes))
		}})
		t.Cleanup(func() {
			if len(sizes) > 0 {
				require.Equal(t, 1, sizes[0], "the first response is the root alone")
			}
		})
		return &sizes
	}
	t.Run("the root alone, then the rest from the same peer: the tree, from that peer", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		sizes := batches(t, fx, "a")
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
		assert.Len(t, *sizes, loadChanges+1)
	})
	t.Run("the root alone, then the peer drops: nothing is stored, and the next gives the whole tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges, before: func() {
			_, err := fx.storage.TreeStorage(context.Background(), fx.treeId)
			require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		}})
		// what the first peer left held is not joined to the responses of the next
		var validated [][]string
		fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
			var ids []string
			for _, change := range payload.Changes {
				ids = append(ids, change.Id)
			}
			validated = append(validated, ids)
			return objecttree.ValidateRawTreeDefault(payload, storageCreator, aclList)
		}

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, [][]string{{fx.treeId, fx.changes[0].Id}}, validated)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		// the next candidate is asked for the tree, not for the rest of one
		require.Len(t, fx.client.asked, 2)
		assert.Nil(t, fx.client.asked[1].heads)
	})
	t.Run("the root alone, then the peer drops, and nobody else has the tree: the error of the first", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, errStreamDropped)
		_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
	})
	t.Run("the root alone and the end of the stream: a tree of the root, from that peer", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: 0})
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, []string{fx.treeId}, fx.headsOf(st))
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
	})
	t.Run("the root alone of a derived tree and the end of the stream: refused, nothing stored, nobody else asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.asDerived()
		fx.has("a", loadServe{count: 0})
		fx.has("b", loadServe{count: 0})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, objecttree.ErrDerived)
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
		_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
	})
	t.Run("a part that began with the root alone, then another peer gives the rest: the tree, from the other", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		// the root and the first change made the part the other peer is asked to complete
		require.Len(t, fx.client.asked, 2)
		assert.Equal(t, fx.head(1), fx.client.asked[1].heads)
	})
	t.Run("a part that began with the root alone, and nobody has the rest: the part, from the first", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "a", peerId)
		assert.Equal(t, fx.head(1), fx.headsOf(st))
	})
	t.Run("the validator refuses the root with the changes that follow it: the load ends", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		errRejected := errors.New("rejected")
		var payloads []int
		fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
			payloads = append(payloads, len(payload.Changes))
			return nil, errRejected
		}
		fx.has("a", loadServe{count: loadChanges})
		fx.has("b", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Equal(t, errRejected, err)
		assert.Equal(t, []string{"a"}, fx.client.askedPeers())
		// the validator is asked once, about the root with the first change
		assert.Equal(t, []int{2}, payloads)
	})
	t.Run("the root alone of another tree is not held: the next candidate is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.largeFirstChange()
		other := &treechangeproto.RawTreeChangeWithId{Id: fx.root.Id, RawChange: slices.Clone(fx.root.RawChange)}
		other.RawChange[0] ^= 1
		var validated int
		fx.getter.deps.ValidateObjectTree = func(payload treestorage.TreeStorageCreatePayload, storageCreator objecttree.TreeStorageCreator, aclList list.AclList) (objecttree.ObjectTree, error) {
			validated++
			require.Equal(t, fx.root.RawChange, payload.RootRawChange.RawChange)
			return objecttree.ValidateRawTreeDefault(payload, storageCreator, aclList)
		}
		var sent int
		fx.has("a", loadServe{count: loadChanges, change: func(batch int, resp *response.Response) {
			sent++
			resp.Root = other
		}})
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		// the root is refused where it comes, not with the response after it
		assert.Equal(t, 1, sent)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, 1, validated)
		assert.Nil(t, fx.client.asked[1].heads)
	})
}

func TestTreeRemoteGetter_Holder(t *testing.T) {
	t.Run("one peer gave the tree: the tree is received from it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.has("b", loadServe{count: loadChanges})

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, fx.head(loadChanges), tree.Heads())
		assert.Equal(t, []string{"b"}, receives)
		assert.Equal(t, 1, fx.client.broadcasts)
	})
	t.Run("one peer gave a part and no other has more: the tree is received from it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2})
		fx.has("b", loadServe{count: 1})

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, fx.head(2), tree.Heads())
		assert.Equal(t, []string{"a"}, receives)
	})
	t.Run("the peer that gave the rest has the heads of the tree: the tree is received from it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges})

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, fx.head(loadChanges), tree.Heads())
		assert.Equal(t, []string{"b"}, receives)
		assert.Equal(t, 1, fx.client.broadcasts)
	})
	t.Run("one peer gave a tree with two heads in a batch each: the tree is received from it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		holder := newLoadStorage(t).putTree(t, fx, 1)
		other := newLoadStorage(t).putTree(t, fx, 1)
		ofHolder := fx.addChange(holder, false)
		ofOther := fx.addChange(other, false)
		holder.Lock()
		_, err := holder.AddRawChanges(context.Background(), objecttree.RawChangesPayload{
			NewHeads:   []string{ofHolder.Id, ofOther.Id},
			RawChanges: []*treechangeproto.RawTreeChangeWithId{ofOther},
		})
		holder.Unlock()
		require.NoError(t, err)
		var lastHeads []string
		fx.serves("a", holder, loadServe{change: func(batch int, resp *response.Response) {
			lastHeads = resp.Heads
		}})
		fx.lacks("b", spacesyncproto.ErrSpaceMissing)

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{ofHolder.Id, ofOther.Id}, tree.Heads())
		assert.Len(t, lastHeads, 1)
		assert.Equal(t, []string{"a"}, receives)
	})
	t.Run("two peers gave changes the other lacks: the tree is received from no peer", func(t *testing.T) {
		fx := newLoadFixture(t, "node", "device")
		fx.refuse("node")
		device := newLoadStorage(t).putTree(t, fx, 1)
		node := newLoadStorage(t).putTree(t, fx, 1)
		ofDevice := fx.addChange(device, false)
		fx.addChange(device, false)
		ofNode := fx.addChange(node, false)
		fx.serves("device", device, loadServe{dropAfter: 2})
		fx.serves("node", node, loadServe{})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, peer.CtxResponsiblePeers, peerId)
		assert.ElementsMatch(t, []string{ofDevice.Id, ofNode.Id}, fx.headsOf(st))
		assert.Equal(t, []string{"device", "node"}, fx.client.askedPeers())

		fx = newLoadFixture(t, "node", "device")
		fx.refuse("node")
		device = newLoadStorage(t).putTree(t, fx, 1)
		node = newLoadStorage(t).putTree(t, fx, 1)
		fx.addChange(device, false)
		fx.addChange(device, false)
		fx.addChange(node, false)
		fx.serves("device", device, loadServe{dropAfter: 2})
		fx.serves("node", node, loadServe{})
		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Len(t, tree.Heads(), 2)
		assert.Empty(t, receives)
		assert.Equal(t, 1, fx.client.broadcasts)
	})
	t.Run("two peers gave the tree and the last has its heads; one that is behind answers after: received from the last", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b", "c")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("c", loadServe{count: 1})

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, fx.head(2), tree.Heads())
		assert.Equal(t, []string{"b"}, receives)
		assert.Equal(t, []string{"a", "b", "c"}, fx.client.askedPeers())
	})
	t.Run("two peers gave changes the other lacks; one at the heads of the tree answers after: received from no peer", func(t *testing.T) {
		fx := newLoadFixture(t, "device", "node", "c")
		device := newLoadStorage(t).putTree(t, fx, 1)
		node := newLoadStorage(t).putTree(t, fx, 1)
		both := newLoadStorage(t).putTree(t, fx, 1)
		ofDevice := fx.addChange(device, false)
		fx.addChange(device, false)
		ofNode := fx.addChange(node, false)
		fx.addChange(node, false)
		both.Lock()
		_, err := both.AddRawChanges(context.Background(), objecttree.RawChangesPayload{
			NewHeads:   []string{ofDevice.Id, ofNode.Id},
			RawChanges: []*treechangeproto.RawTreeChangeWithId{ofDevice, ofNode},
		})
		both.Unlock()
		require.NoError(t, err)
		fx.serves("device", device, loadServe{dropAfter: 2})
		fx.serves("node", node, loadServe{dropAfter: 2})
		fx.serves("c", both, loadServe{})

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{ofDevice.Id, ofNode.Id}, tree.Heads())
		assert.Empty(t, receives)
		assert.Equal(t, 1, fx.client.broadcasts)
		assert.Equal(t, []string{"device", "node", "c"}, fx.client.askedPeers())
	})
	t.Run("a tree stored meanwhile is received from no peer and not told to the peers", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			return spacesyncproto.ErrSpaceMissing
		})

		tree, receives, err := fx.build(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, fx.head(loadChanges), tree.Heads())
		assert.Empty(t, receives)
		assert.Zero(t, fx.client.broadcasts)
	})
}

// requireDeletedWhileStored tells that err is of a deleted tree of which that many changes
// are stored: not the error a deleter takes for nothing to delete, and what is stored and
// the status are as they were, for the deleter to come again.
func requireDeletedWhileStored(t *testing.T, fx *loadFixture, err error, stored int) {
	require.ErrorIs(t, err, errDeletedWhileStored)
	require.NotErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
	st, err := fx.storage.TreeStorage(context.Background(), fx.treeId)
	require.NoError(t, err)
	assert.Equal(t, fx.head(stored), fx.headsOf(st))
	var ids []string
	require.NoError(t, st.GetAfterOrder(context.Background(), "", func(_ context.Context, change objecttree.StorageChange) (bool, error) {
		ids = append(ids, change.Id)
		return true, nil
	}))
	want := []string{fx.treeId}
	for _, change := range fx.changes[:stored] {
		want = append(want, change.Id)
	}
	assert.Equal(t, want, ids)
	assert.Equal(t, headstorage.DeletedStatusQueued, fx.deletedStatus())
}

func TestTreeRemoteGetter_Deleted(t *testing.T) {
	t.Run("a named peer drops and the tree is deleted after its first batch", func(t *testing.T) {
		fx := newLoadFixture(t)
		fx.has("a", loadServe{count: loadChanges, dropAfter: 2, change: func(batch int, resp *response.Response) {
			if batch == 1 {
				fx.storage.markDeleted(t, fx.treeId)
			}
		}})

		_, _, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "a"))
		requireDeletedWhileStored(t, fx, err, 2)
	})
	t.Run("a drop, and the tree is deleted while the next candidate is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.answer("b", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, 1)
	})
	t.Run("the deletion is done before a later candidate gives the tree: refused without storing", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.mark(t, fx.treeId, headstorage.DeletedStatusDeleted)
			return spacesyncproto.ErrSpaceMissing
		})
		fx.has("b", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
		_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
		assert.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		assert.Equal(t, headstorage.DeletedStatusDeleted, fx.deletedStatus())
		assert.Equal(t, []string{"a", "b"}, fx.client.askedPeers())
	})
	t.Run("a child of a tree queued for deletion from a later candidate: the tree, queued too", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.asChildOfDeleted()
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, headstorage.DeletedStatusQueued, fx.deletedStatus())
	})
	t.Run("a child of a tree queued for deletion, a drop, then a peer that has the rest: the tree, queued too", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.asChildOfDeleted()
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		fx.has("b", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.Equal(t, headstorage.DeletedStatusQueued, fx.deletedStatus())
	})
	t.Run("stored by another and deleted while every candidate lacks it", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)
		fx.answer("b", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.putTree(t, fx, loadChanges)
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, loadChanges)
	})
	t.Run("deleted with nothing stored: the error of a deleted tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			fx.storage.markDeleted(t, fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
	})
}

func TestTreeRemoteGetter_RemoteLoads(t *testing.T) {
	t.Run("marked while a peer is asked for the rest of a stored part, not after", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		fx.has("a", loadServe{count: loadChanges, dropAfter: 1})
		var marked, stored bool
		fx.has("b", loadServe{count: loadChanges, before: func() {
			marked = loads.Has(fx.treeId)
			_, err := fx.storage.TreeStorage(context.Background(), fx.treeId)
			stored = err == nil
		}})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.True(t, stored, "the part is stored while the second peer is asked")
		assert.True(t, marked)
		assert.False(t, loads.Has(fx.treeId))
	})
	t.Run("not marked after every candidate lacks the tree", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		var marked bool
		fx.answer("a", func(ctx context.Context, req *objectmessages.Request, collector syncdeps.ResponseCollector) error {
			marked = loads.Has(fx.treeId)
			return spacesyncproto.ErrSpaceMissing
		})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Error(t, err)
		assert.True(t, marked)
		assert.False(t, loads.Has(fx.treeId))
	})
	t.Run("marked while the peers to ask are looked for", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		// an app may wait here for a peer to connect, and another writer may store the tree
		var marked bool
		fx.getter.deps.PeerGetter = loadPeersFunc(func(ctx context.Context) ([]peer.Peer, error) {
			marked = loads.Has(fx.treeId)
			return []peer.Peer{loadPeer{id: "a"}}, nil
		})
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.Error(t, err)
		assert.True(t, marked)
		assert.False(t, loads.Has(fx.treeId))
	})
	t.Run("stored by another between the first lookup and the mark: that tree, and nobody is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		// a request of a peer that comes now finds the tree stored and not marked, and
		// waits for this load: the load must not go on to ask peers
		var markedAtSecond bool
		lookups := &loadStoredAfterMiss{loadStorage: fx.storage, store: func() {
			require.False(t, loads.Has(fx.treeId))
			fx.storage.putTree(t, fx, loadChanges)
		}, beforeSecond: func() {
			markedAtSecond = loads.Has(fx.treeId)
		}}
		fx.getter.deps.SpaceStorage = lookups
		fx.has("a", loadServe{count: loadChanges})

		st, peerId, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		// a mark set after the second lookup would leave the request a way in between them
		assert.True(t, markedAtSecond, "the tree is marked before the second lookup reads the storage")
		assert.Equal(t, 2, lookups.calls)
		assert.Empty(t, fx.client.asked)
		assert.Empty(t, peerId)
		assert.Equal(t, fx.head(loadChanges), fx.headsOf(st))
		assert.False(t, loads.Has(fx.treeId))
	})
	t.Run("stored by another and deleted between the first lookup and the mark: nobody is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		fx.getter.deps.RemoteLoads = spacestate.NewRemoteLoads()
		fx.getter.deps.SpaceStorage = &loadStoredAfterMiss{loadStorage: fx.storage, store: func() {
			fx.storage.putTree(t, fx, loadChanges)
			fx.storage.markDeleted(t, fx.treeId)
		}}
		fx.has("a", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, loadChanges)
		assert.Empty(t, fx.client.asked)
	})
	t.Run("stored by another and deleted after the mark, before the second lookup: nobody is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		var marked bool
		fx.getter.deps.SpaceStorage = &loadStoredAfterMiss{loadStorage: fx.storage, store: func() {}, beforeSecond: func() {
			marked = loads.Has(fx.treeId)
			fx.storage.putTree(t, fx, loadChanges)
			fx.storage.markDeleted(t, fx.treeId)
		}}
		fx.has("a", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		requireDeletedWhileStored(t, fx, err, loadChanges)
		assert.True(t, marked)
		assert.Empty(t, fx.client.asked)
	})
	t.Run("deleted, with nothing left of it, between the check of deletion and the mark: nobody is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		var marked bool
		fx.getter.deps.SpaceStorage = &loadHeadCalls{loadStorage: fx.storage, onGetEntry: func(call int) error {
			// the first check of deletion found none; the one after the mark finds it done
			if call == 2 {
				marked = loads.Has(fx.treeId)
				fx.storage.mark(t, fx.treeId, headstorage.DeletedStatusDeleted)
			}
			return nil
		}}
		fx.has("a", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.ErrorIs(t, err, spacestorage.ErrTreeStorageAlreadyDeleted)
		assert.True(t, marked)
		// a peer that still has the tree would give the deleted tree back
		assert.Empty(t, fx.client.asked)
		_, err = fx.storage.TreeStorage(context.Background(), fx.treeId)
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
	})
	for name, at := range map[string]int{"before the second lookup": 0, "while the second lookup finds no tree": 2} {
		t.Run("the caller is done "+name+": its error, and no peer is looked for", func(t *testing.T) {
			fx := newLoadFixture(t, "a")
			loads := spacestate.NewRemoteLoads()
			fx.getter.deps.RemoteLoads = loads
			ctx, cancel := context.WithCancel(fx.responsibleCtx())
			var lookedFor int
			fx.getter.deps.PeerGetter = loadPeersFunc(func(context.Context) ([]peer.Peer, error) {
				lookedFor++
				return []peer.Peer{loadPeer{id: "a"}}, nil
			})
			lookups := &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
				if call == at {
					cancel()
				}
				return nil
			}}
			fx.getter.deps.SpaceStorage = lookups
			if at == 0 {
				// the caller leaves as the first check of deletion ends
				fx.getter.deps.SpaceStorage = &loadHeadCalls{loadStorage: fx.storage, onGetEntry: func(int) error {
					cancel()
					return anystore.ErrDocNotFound
				}}
			}
			fx.has("a", loadServe{count: loadChanges})

			_, _, err := fx.getter.getTree(ctx)
			require.Equal(t, context.Canceled, err)
			assert.Zero(t, lookedFor)
			assert.Empty(t, fx.client.asked)
			assert.False(t, loads.Has(fx.treeId))
		})
	}
	t.Run("marked before the second lookup, which finds no tree, reads the storage", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		marked := map[int]bool{}
		fx.getter.deps.SpaceStorage = &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(call int) error {
			marked[call] = loads.Has(fx.treeId)
			return nil
		}}
		fx.has("a", loadServe{count: loadChanges})

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		// the first lookup, then the one after the mark; a peer gave the tree, so no last one
		assert.Equal(t, map[int]bool{1: false, 2: true}, marked)
		assert.Len(t, fx.client.asked, 1)
	})
	t.Run("a load from a named peer is marked while the peer is asked", func(t *testing.T) {
		fx := newLoadFixture(t, "a", "b")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		var marked bool
		fx.has("b", loadServe{count: loadChanges, before: func() {
			marked = loads.Has(fx.treeId)
		}})

		_, peerId, err := fx.getter.getTree(peer.CtxWithPeerId(context.Background(), "b"))
		require.NoError(t, err)
		assert.Equal(t, "b", peerId)
		assert.True(t, marked)
		assert.False(t, loads.Has(fx.treeId))
	})
	t.Run("a load that panics while a peer is asked leaves no mark", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		fx.answer("a", func(context.Context, *objectmessages.Request, syncdeps.ResponseCollector) error {
			require.True(t, loads.Has(fx.treeId))
			panic("the collector panics")
		})

		require.Panics(t, func() { _, _, _ = fx.getter.getTree(fx.responsibleCtx()) })
		assert.False(t, loads.Has(fx.treeId))
	})
	t.Run("a load with no peer in the context is never marked and reads the storage twice", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		var marked bool
		reads := &loadReads{loadStorage: fx.storage, onRead: func() {
			marked = marked || loads.Has(fx.treeId)
		}}
		fx.getter.deps.SpaceStorage = reads

		_, _, err := fx.getter.getTree(context.Background())
		require.ErrorIs(t, err, treestorage.ErrUnknownTreeId)
		// it asks nobody, so no request of a peer can wait for it
		assert.False(t, marked)
		assert.Equal(t, 1, reads.trees)
		assert.Equal(t, 1, reads.entries)
		assert.Empty(t, fx.client.asked)
	})
	t.Run("not marked while the peer is read from the context, marked once the peers are looked for", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		ctx := &loadMarkCtx{Context: fx.responsibleCtx(), marked: func() bool { return loads.Has(fx.treeId) }}
		var atPeers bool
		fx.getter.deps.PeerGetter = loadPeersFunc(func(context.Context) ([]peer.Peer, error) {
			atPeers = loads.Has(fx.treeId)
			return []peer.Peer{loadPeer{id: "a"}}, nil
		})
		fx.lacks("a", spacesyncproto.ErrSpaceMissing)

		_, _, err := fx.getter.getTree(ctx)
		require.Error(t, err)
		// a load with no peer ends where the peer is read: a mark set before that would
		// refuse requests for a load that asks nobody
		require.NotEmpty(t, ctx.atValue)
		assert.False(t, ctx.atValue[0], "the tree is marked before the peer is read from the context")
		assert.True(t, atPeers)
	})
	t.Run("a stored tree is not marked while it is looked up, and asks nobody", func(t *testing.T) {
		fx := newLoadFixture(t, "a")
		loads := spacestate.NewRemoteLoads()
		fx.getter.deps.RemoteLoads = loads
		fx.storage.putTree(t, fx, loadChanges)
		lookups := &loadStorageCalls{loadStorage: fx.storage, onTreeStorage: func(int) error {
			assert.False(t, loads.Has(fx.treeId))
			return nil
		}}
		fx.getter.deps.SpaceStorage = lookups

		_, _, err := fx.getter.getTree(fx.responsibleCtx())
		require.NoError(t, err)
		assert.Equal(t, 1, lookups.calls)
		assert.Empty(t, fx.client.asked)
		assert.False(t, loads.Has(fx.treeId))
	})
}

// loadPeersFunc is a peer getter that runs the func for the responsible peers.
type loadPeersFunc func(ctx context.Context) ([]peer.Peer, error)

func (f loadPeersFunc) GetResponsiblePeers(ctx context.Context) ([]peer.Peer, error) {
	return f(ctx)
}

// loadStoredAfterMiss runs store after the first lookup of a tree, which finds none: another
// writer stores the tree while the load goes from that lookup to its mark.
type loadStoredAfterMiss struct {
	*loadStorage
	calls int
	store func()
	// beforeSecond, when set, runs before the second lookup reads the storage
	beforeSecond func()
}

func (s *loadStoredAfterMiss) TreeStorage(ctx context.Context, id string) (objecttree.Storage, error) {
	if s.calls == 1 && s.beforeSecond != nil {
		s.beforeSecond()
	}
	st, err := s.loadStorage.TreeStorage(ctx, id)
	if s.calls++; s.calls == 1 {
		s.store()
	}
	return st, err
}

// loadReads counts what the loader reads of the storage: the lookups of a tree and the
// reads of a head entry for the check of deletion.
type loadReads struct {
	*loadStorage
	trees   int
	entries int
	// onRead, when set, runs before each read
	onRead func()
}

func (s *loadReads) read() {
	if s.onRead != nil {
		s.onRead()
	}
}

func (s *loadReads) TreeStorage(ctx context.Context, id string) (objecttree.Storage, error) {
	s.read()
	s.trees++
	return s.loadStorage.TreeStorage(ctx, id)
}

func (s *loadReads) HeadStorage() headstorage.HeadStorage {
	return loadReadHeads{HeadStorage: s.loadStorage.headStorage, reads: s}
}

type loadReadHeads struct {
	headstorage.HeadStorage
	reads *loadReads
}

func (h loadReadHeads) GetEntry(ctx context.Context, id string) (headstorage.HeadsEntry, error) {
	h.reads.read()
	h.reads.entries++
	return h.HeadStorage.GetEntry(ctx, id)
}

// loadMarkCtx notes, at each read of a value of the peer package, whether the tree is
// marked: the first such read of a load is the one of its peer.
type loadMarkCtx struct {
	context.Context
	marked  func() bool
	atValue []bool
}

func (c *loadMarkCtx) Value(key any) any {
	if strings.HasPrefix(fmt.Sprintf("%T", key), "peer.") {
		c.atValue = append(c.atValue, c.marked())
	}
	return c.Context.Value(key)
}
