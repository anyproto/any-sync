package objectmessages

import (
	"fmt"
	"sync"

	"storj.io/drpc"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/protobuf"
)

var messagePool = &sync.Pool{
	New: func() interface{} {
		return &spacesyncproto.ObjectSyncMessage{}
	},
}

func NewMessage() *spacesyncproto.ObjectSyncMessage {
	objMsg := messagePool.Get().(*spacesyncproto.ObjectSyncMessage)
	objMsg.SpaceId = ""
	objMsg.ObjectId = ""
	objMsg.ObjectType = 0
	objMsg.ReplyId = ""
	objMsg.RequestId = ""
	objMsg.Payload = objMsg.Payload[:0]
	// a head update that read the notice keeps it; the next message starts without one
	objMsg.WriteDenied = nil
	return objMsg
}

func FreeHeadUpdate(update *HeadUpdate) {
	if update.msg == nil {
		return
	}
	objMsg := update.msg
	update.Bytes = nil
	update.msg = nil
	messagePool.Put(objMsg)
}

type BroadcastOptions struct {
	EmptyPeers []string
}

type InnerHeadUpdate interface {
	Marshall(data ObjectMeta) ([]byte, error)
	Prepare() error
	Heads() []string
	MsgSize() uint64
	ObjectType() spacesyncproto.ObjectType
}

type ObjectMeta struct {
	PeerId   string
	ObjectId string
	SpaceId  string
}

type HeadUpdate struct {
	Meta        ObjectMeta
	Bytes       []byte
	Update      InnerHeadUpdate
	msg         *spacesyncproto.ObjectSyncMessage
	writeDenied *spacesyncproto.WriteDenied
	objectType  spacesyncproto.ObjectType
}

// WriteDenied returns the notice of a node that dropped writes of the receiving account;
// nil for every other message. A notice has no space id and no payload: its space is in the notice.
func (h *HeadUpdate) WriteDenied() *spacesyncproto.WriteDenied {
	return h.writeDenied
}

func (h *HeadUpdate) MsgSize() uint64 {
	var byteSize uint64
	if h.Update != nil {
		byteSize += h.Update.MsgSize()
	} else {
		byteSize += uint64(len(h.Bytes))
	}
	return byteSize + uint64(len(h.Meta.PeerId)) + uint64(len(h.Meta.ObjectId)) + uint64(len(h.Meta.SpaceId))
}

func (h *HeadUpdate) Size() int {
	return int(h.MsgSize())
}

func (h *HeadUpdate) SetPeerId(peerId string) {
	h.Meta.PeerId = peerId
}

func (h *HeadUpdate) SetProtoMessage(message protobuf.Message) error {
	var (
		msg *spacesyncproto.ObjectSyncMessage
		ok  bool
	)
	if msg, ok = message.(*spacesyncproto.ObjectSyncMessage); !ok {
		return fmt.Errorf("unexpected message type: %T", message)
	}
	h.msg = msg
	h.writeDenied = msg.WriteDenied
	h.Bytes = msg.GetPayload()
	h.Meta.SpaceId = msg.SpaceId
	h.Meta.ObjectId = msg.ObjectId
	h.objectType = msg.GetObjectType()
	return nil
}

func (h *HeadUpdate) ProtoMessage() (protobuf.Message, error) {
	if h.Update != nil {
		payload, err := h.Update.Marshall(h.Meta)
		if err != nil {
			return nil, err
		}
		return &spacesyncproto.ObjectSyncMessage{
			SpaceId:    h.Meta.SpaceId,
			Payload:    payload,
			ObjectId:   h.Meta.ObjectId,
			ObjectType: h.Update.ObjectType(),
		}, nil
	}
	return NewMessage(), nil
}

func (h *HeadUpdate) ObjectType() spacesyncproto.ObjectType {
	return h.objectType
}

func (h *HeadUpdate) SpaceId() string {
	return h.Meta.SpaceId
}

func (h *HeadUpdate) PeerId() string {
	return h.Meta.PeerId
}

func (h *HeadUpdate) ObjectId() string {
	return h.Meta.ObjectId
}

func (h *HeadUpdate) Copy() drpc.Message {
	return &HeadUpdate{
		Meta:        h.Meta,
		Bytes:       h.Bytes,
		Update:      h.Update,
		msg:         h.msg,
		writeDenied: h.writeDenied,
		objectType:  h.objectType,
	}
}
