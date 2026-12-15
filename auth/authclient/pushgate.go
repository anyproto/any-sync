package authclient

import (
	"slices"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/nodeconf"
)

// NewPushGate returns the syncdeps.PushGate of an app that has a Client. The spaces
// offer a tree node no write that CanWrite tells it would refuse. Every other peer is
// offered everything. Of the refusals of a node the gate passes that of a space push
// to WriteDenied. A node that drops a head update or key-value values says so with a
// notice on the sync stream, where its WriteGate sends one: the app that takes the
// HeadUpdate passes its WriteDenied to the Client.
func NewPushGate() syncdeps.PushGate {
	return &pushGate{}
}

type pushGate struct {
	client   Client
	nodeConf nodeconf.Service
}

func (g *pushGate) Init(a *app.App) (err error) {
	g.client = a.MustComponent(CName).(Client)
	g.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	return nil
}

func (g *pushGate) Name() string {
	return syncdeps.CNamePushGate
}

func (g *pushGate) AllowPush(peerId, spaceId string) bool {
	if !slices.Contains(g.nodeConf.NodeTypes(peerId), nodeconf.NodeTypeTree) {
		return true
	}
	return g.client.CanWrite(authproto.Permission_SyncWrite, spaceId)
}

func (g *pushGate) PushFailed(peerId, spaceId string, err error) {
	if auth.IsGrantDenied(err) {
		g.client.WriteDenied(peerId, authproto.Permission_SyncWrite, spaceId)
	}
}
