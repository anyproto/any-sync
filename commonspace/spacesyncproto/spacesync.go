//go:generate mockgen -destination mock_spacesyncproto/mock_spacesyncproto.go github.com/anyproto/any-sync/commonspace/spacesyncproto DRPCSpaceSyncClient
package spacesyncproto

import (
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/protobuf"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc"
)

type ObjectSyncStream = DRPCSpaceSync_ObjectSyncStreamStream

type ClientFactoryFunc func(cc drpc.Conn) DRPCSpaceSyncClient

func (c ClientFactoryFunc) Client(cc drpc.Conn) DRPCSpaceSyncClient {
	return c(cc)
}

type ClientFactory interface {
	Client(cc drpc.Conn) DRPCSpaceSyncClient
}

func MarshallSyncMessage(message proto.Message, spaceId, objectId string) (objMsg *ObjectSyncMessage, err error) {
	payload, err := message.(protobuf.Message).MarshalVT()
	if err != nil {
		return
	}
	objMsg = &ObjectSyncMessage{
		Payload:  payload,
		ObjectId: objectId,
		SpaceId:  spaceId,
	}
	return
}

// NewWriteDenied builds the notice a node sends when it drops writes of the receiving account.
// The space id and the payload stay empty, so a peer that does not know the notice reads an empty subscription.
func NewWriteDenied(spaceId string, perm authproto.Permission) *ObjectSyncMessage {
	return &ObjectSyncMessage{
		WriteDenied: &WriteDenied{SpaceId: spaceId, Perm: perm},
	}
}
