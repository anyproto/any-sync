package authclient_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authclient/mock_authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
)

func TestPushGate(t *testing.T) {
	const (
		treeNode = "treeNode"
		fileNode = "fileNode"
		device   = "device"
		spaceId  = "spaceId"
	)
	newGate := func(t *testing.T) (syncdeps.PushGate, *mock_authclient.MockClient) {
		ctrl := gomock.NewController(t)
		client := mock_authclient.NewMockClient(ctrl)
		client.EXPECT().Name().AnyTimes().Return(authclient.CName)
		conf := mock_nodeconf.NewMockService(ctrl)
		conf.EXPECT().Name().AnyTimes().Return(nodeconf.CName)
		conf.EXPECT().NodeTypes(treeNode).AnyTimes().Return([]nodeconf.NodeType{nodeconf.NodeTypeFile, nodeconf.NodeTypeTree})
		conf.EXPECT().NodeTypes(fileNode).AnyTimes().Return([]nodeconf.NodeType{nodeconf.NodeTypeFile})
		conf.EXPECT().NodeTypes(device).AnyTimes().Return(nil)
		a := new(app.App)
		a.Register(client).Register(conf)
		gate := authclient.NewPushGate()
		assert.Equal(t, syncdeps.CNamePushGate, gate.Name())
		assert.NoError(t, gate.Init(a))
		return gate, client
	}

	t.Run("a tree node is offered what the client can write", func(t *testing.T) {
		for _, canWrite := range []bool{true, false} {
			gate, client := newGate(t)
			client.EXPECT().CanWrite(authproto.Permission_SyncWrite, spaceId).Return(canWrite)
			assert.Equal(t, canWrite, gate.AllowPush(treeNode, spaceId))
		}
	})
	t.Run("every other peer is offered everything", func(t *testing.T) {
		gate, _ := newGate(t)
		assert.True(t, gate.AllowPush(fileNode, spaceId))
		assert.True(t, gate.AllowPush(device, spaceId))
	})
	t.Run("a grant denial reaches the client", func(t *testing.T) {
		gate, client := newGate(t)
		client.EXPECT().WriteDenied(treeNode, authproto.Permission_SyncWrite, spaceId)
		gate.PushFailed(treeNode, spaceId, auth.ErrGrantRequired)
	})
	t.Run("another error does not", func(t *testing.T) {
		gate, _ := newGate(t)
		gate.PushFailed(treeNode, spaceId, errors.New("no connection"))
		gate.PushFailed(treeNode, spaceId, nil)
	})
}
