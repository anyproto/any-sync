//go:generate mockgen -destination mock_objectmanager/mock_objectmanager.go github.com/anyproto/any-sync/commonspace/objectmanager ObjectManager
package objectmanager

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/object/syncobjectgetter"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/object/treemanager"
	"github.com/anyproto/any-sync/commonspace/settings"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/nodeconf"
)

var (
	ErrSpaceClosed = errors.New("space is closed")
	ErrNotTree     = errors.New("object is not a tree")
	// ErrObjectNotStored is the error of GetStoredObject for a tree this device does not store
	ErrObjectNotStored = errors.New("object is not stored")
	// ErrObjectLoading is the error of GetStoredObject for a tree whose load asks peers
	ErrObjectLoading = errors.New("object is loading from peers")
)

type ObjectManager interface {
	treemanager.TreeManager
	AddObject(object syncobjectgetter.SyncObject)
	GetObject(ctx context.Context, objectId string) (obj syncobjectgetter.SyncObject, err error)
	// GetStoredObject is GetObject for the request of a peer. On a device it does not
	// call the tree manager for a tree that is not stored or whose load asks peers: the
	// tree manager may wait for a load that waits for the answer of that same peer.
	// A node responsible for the space answers as GetObject does.
	GetStoredObject(ctx context.Context, objectId string) (obj syncobjectgetter.SyncObject, err error)
}

type objectManager struct {
	treemanager.TreeManager
	spaceId         string
	reservedObjects []syncobjectgetter.SyncObject
	spaceIsClosed   *atomic.Bool
	remoteLoads     *spacestate.RemoteLoads
	spaceStorage    spacestorage.SpaceStorage
	nodeConf        nodeconf.NodeConf
}

func New(manager treemanager.TreeManager) ObjectManager {
	return &objectManager{
		TreeManager: manager,
	}
}

func (o *objectManager) Init(a *app.App) (err error) {
	state := a.MustComponent(spacestate.CName).(*spacestate.SpaceState)
	o.spaceId = state.SpaceId
	o.spaceIsClosed = state.SpaceIsClosed
	o.remoteLoads = state.RemoteLoads
	o.spaceStorage = a.MustComponent(spacestorage.CName).(spacestorage.SpaceStorage)
	o.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.NodeConf)
	settingsObject := a.MustComponent(settings.CName).(settings.Settings).SettingsObject()
	acl := a.MustComponent(syncacl.CName).(syncacl.SyncAcl)
	o.AddObject(settingsObject)
	o.AddObject(acl)
	return nil
}

func (o *objectManager) Run(ctx context.Context) (err error) {
	return nil
}

func (o *objectManager) Close(ctx context.Context) (err error) {
	return nil
}

func (o *objectManager) AddObject(object syncobjectgetter.SyncObject) {
	o.reservedObjects = append(o.reservedObjects, object)
}

func (o *objectManager) Name() string {
	return treemanager.CName
}

func (o *objectManager) GetTree(ctx context.Context, spaceId, treeId string) (objecttree.ObjectTree, error) {
	if o.spaceIsClosed.Load() {
		return nil, ErrSpaceClosed
	}
	if obj := o.getReservedObject(treeId); obj != nil {
		objTree, ok := obj.(objecttree.ObjectTree)
		if !ok {
			return nil, ErrNotTree
		}
		return objTree, nil
	}
	return o.TreeManager.GetTree(ctx, spaceId, treeId)
}

func (o *objectManager) getReservedObject(id string) syncobjectgetter.SyncObject {
	for _, obj := range o.reservedObjects {
		if obj != nil && obj.Id() == id {
			return obj
		}
	}
	return nil
}

func (o *objectManager) GetObject(ctx context.Context, objectId string) (obj syncobjectgetter.SyncObject, err error) {
	if o.spaceIsClosed.Load() {
		return nil, ErrSpaceClosed
	}
	if obj := o.getReservedObject(objectId); obj != nil {
		return obj, nil
	}
	t, err := o.TreeManager.GetTree(ctx, o.spaceId, objectId)
	if err != nil {
		return
	}
	obj = t.(syncobjectgetter.SyncObject)
	return
}

func (o *objectManager) GetStoredObject(ctx context.Context, objectId string) (obj syncobjectgetter.SyncObject, err error) {
	if o.spaceIsClosed.Load() {
		return nil, ErrSpaceClosed
	}
	if obj := o.getReservedObject(objectId); obj != nil {
		return obj, nil
	}
	if err = o.checkStored(ctx, objectId); err != nil {
		return nil, err
	}
	return o.GetObject(ctx, objectId)
}

// checkStored returns an error for a tree GetStoredObject does not ask the tree manager for.
func (o *objectManager) checkStored(ctx context.Context, objectId string) error {
	// a node asks only a peer that has the tree, so its load waits for no asker
	if o.nodeConf.IsResponsible(o.spaceId) {
		return nil
	}
	// a marked tree needs no read of the storage: the request does not wait for a reader
	if o.remoteLoads.Has(objectId) {
		return ErrObjectLoading
	}
	// stored is what the loader takes for stored: an entry of heads with no root is not,
	// and the loader would ask peers for it. The storage is not closed: closing it closes
	// the collection of changes that every open tree shares.
	if _, err := o.spaceStorage.TreeStorage(ctx, objectId); err != nil {
		if errors.Is(err, treestorage.ErrUnknownTreeId) {
			return ErrObjectNotStored
		}
		return err
	}
	// the mark is read again after the storage, and this is the read that counts. A load
	// marks the tree before it stores a part of it, and looks for the tree again after
	// its mark: a tree found stored and not marked here is stored for the load too, which
	// then asks nobody.
	if o.remoteLoads.Has(objectId) {
		return ErrObjectLoading
	}
	return nil
}
