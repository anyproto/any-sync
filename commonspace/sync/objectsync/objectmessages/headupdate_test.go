package objectmessages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
)

// read decodes data into a head update the way a stream does.
func read(t *testing.T, data []byte) *HeadUpdate {
	update := &HeadUpdate{}
	msg, err := update.ProtoMessage()
	require.NoError(t, err)
	require.NoError(t, msg.UnmarshalVT(data))
	require.NoError(t, update.SetProtoMessage(msg))
	return update
}

func TestHeadUpdate_WriteDenied(t *testing.T) {
	notice, err := spacesyncproto.NewWriteDenied("space1", authproto.Permission_SyncWrite).MarshalVT()
	require.NoError(t, err)
	regular, err := (&spacesyncproto.ObjectSyncMessage{SpaceId: "space1", ObjectId: "object1", Payload: []byte("payload")}).MarshalVT()
	require.NoError(t, err)

	denied := read(t, notice)
	require.NotNil(t, denied.WriteDenied())
	assert.Equal(t, "space1", denied.WriteDenied().SpaceId)
	assert.Equal(t, authproto.Permission_SyncWrite, denied.WriteDenied().Perm)
	// a peer that does not know the notice reads an empty subscription
	assert.Empty(t, denied.SpaceId())
	assert.Empty(t, denied.Bytes)
	assert.Same(t, denied.WriteDenied(), denied.Copy().(*HeadUpdate).WriteDenied())

	// the pooled message goes on to other updates: none of them inherits the notice
	kept := denied.WriteDenied()
	FreeHeadUpdate(denied)
	for range 100 {
		update := read(t, regular)
		require.Nil(t, update.WriteDenied())
		assert.Equal(t, "space1", update.SpaceId())
		FreeHeadUpdate(update)
	}
	assert.Equal(t, "space1", kept.SpaceId, "a notice that was read stays as it was")
}
