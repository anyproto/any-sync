//go:generate mockgen -destination mock_settings/mock_settings.go github.com/anyproto/any-sync/commonspace/settings Settings
package settings

import (
	"context"
	"errors"
	"sync"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/deletionmanager"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/updatelistener"
	"github.com/anyproto/any-sync/commonspace/objecttreebuilder"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
)

const CName = "common.commonspace.settings"

type Settings interface {
	DeleteTree(ctx context.Context, id string) (err error)
	// SyncWithPeer synchronizes the space settings tree with p before returning.
	SyncWithPeer(ctx context.Context, p peer.Peer) (err error)
	SettingsObject() SettingsObject
	app.ComponentRunnable
}

func New() Settings {
	return &settings{}
}

type settings struct {
	account        accountservice.Service
	storage        spacestorage.SpaceStorage
	configuration  nodeconf.NodeConf
	treeBuilder    objecttreebuilder.TreeBuilderComponent
	settingsObject SettingsObject
	syncSem        chan struct{}
	semOnce        sync.Once
}

func (s *settings) Init(a *app.App) (err error) {
	s.account = a.MustComponent(accountservice.CName).(accountservice.Service)
	s.configuration = a.MustComponent(nodeconf.CName).(nodeconf.NodeConf)
	s.treeBuilder = a.MustComponent(objecttreebuilder.CName).(objecttreebuilder.TreeBuilderComponent)
	sharedState := a.MustComponent(spacestate.CName).(*spacestate.SpaceState)
	s.storage = a.MustComponent(spacestorage.CName).(spacestorage.SpaceStorage)

	getAuthor := func(objectId string) (crypto.PubKey, error) {
		return objectAuthor(s.storage, objectId)
	}
	deps := Deps{
		BuildFunc: func(ctx context.Context, id string, listener updatelistener.UpdateListener) (t synctree.SyncTree, err error) {
			res, err := s.treeBuilder.BuildTree(ctx, id, objecttreebuilder.BuildTreeOpts{
				Listener: listener,
				// space settings document should not have empty data
				TreeBuilder: objecttree.BuildObjectTreeWithContentValidator(newSettingsContentValidator(getAuthor)),
			})
			log.Debug("building settings tree", zap.String("id", id), zap.String("spaceId", sharedState.SpaceId))
			if err != nil {
				return
			}
			t = res.(synctree.SyncTree)
			return
		},
		Account:       s.account,
		Store:         s.storage,
		Configuration: s.configuration,
		DelManager:    a.MustComponent(deletionmanager.CName).(deletionmanager.DeletionManager),
	}
	s.settingsObject = NewSettingsObject(deps, sharedState.SpaceId)
	return nil
}

func (s *settings) Name() (name string) {
	return CName
}

func (s *settings) Run(ctx context.Context) (err error) {
	return s.settingsObject.Init(ctx)
}

func (s *settings) Close(ctx context.Context) (err error) {
	return s.settingsObject.Close()
}

func (s *settings) DeleteTree(ctx context.Context, id string) (err error) {
	return s.settingsObject.DeleteObject(ctx, id)
}

func (s *settings) SyncWithPeer(ctx context.Context, p peer.Peer) (err error) {
	if s.settingsObject == nil {
		return synctree.ErrSyncTreeClosed
	}
	if err = s.acquireSync(ctx); err != nil {
		s.queueAsyncFallback(p, err)
		return err
	}
	defer s.releaseSync()
	if full, ok := s.settingsObject.(synctree.FullSyncer); ok {
		if err = full.SyncFull(ctx, p); err != nil {
			s.queueAsyncFallback(p, err)
		}
		return err
	}
	return s.settingsObject.SyncWithPeer(ctx, p)
}

func (s *settings) queueAsyncFallback(p peer.Peer, syncErr error) {
	if errors.Is(syncErr, synctree.ErrSyncTreeClosed) ||
		errors.Is(syncErr, synctree.ErrSyncTreeDeleted) ||
		isInvalidSettingsError(syncErr) {
		return
	}
	if qErr := s.settingsObject.SyncWithPeer(context.Background(), p); qErr != nil &&
		!errors.Is(qErr, synctree.ErrSyncTreeClosed) &&
		!errors.Is(qErr, synctree.ErrSyncTreeDeleted) {
		log.Warn("failed to queue async settings sync fallback", zap.Error(qErr))
	}
}

func (s *settings) acquireSync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.semOnce.Do(func() {
		s.syncSem = make(chan struct{}, 1)
		s.syncSem <- struct{}{}
	})
	select {
	case <-s.syncSem:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *settings) releaseSync() {
	s.syncSem <- struct{}{}
}

func (s *settings) SettingsObject() SettingsObject {
	return s.settingsObject
}

func isInvalidSettingsError(err error) bool {
	if errors.Is(err, list.ErrNoSuchRecord) {
		return false
	}
	return errors.Is(err, objecttree.ErrHasInvalidChanges) ||
		errors.Is(err, list.ErrInsufficientPermissions) ||
		errors.Is(err, list.ErrNoReadKey) ||
		errors.Is(err, objecttree.ErrIncorrectCid) ||
		errors.Is(err, objecttree.ErrIncorrectSignature) ||
		errors.Is(err, objecttree.ErrEmptyChange)
}
