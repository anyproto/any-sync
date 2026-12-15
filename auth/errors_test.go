package auth

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"storj.io/drpc/drpcerr"

	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotov2/fileprotov2err"
	"github.com/anyproto/any-sync/commonspace/pubsub/pubsubproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
)

func TestIsGrantDenied(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		denied bool
	}{
		"nil":                {nil, false},
		"plain":              {errors.New("grant required"), false},
		"auth":               {ErrGrantRequired, true},
		"auth wrapped":       {fmt.Errorf("push: %w", ErrGrantRequired), true},
		"auth off the wire":  {rpcerr.Unwrap(drpcerr.WithCode(errors.New("remote"), 1401)), true},
		"auth raw wire code": {drpcerr.WithCode(errors.New("remote"), 1401), true},
		"filenode2":          {fileprotov2err.ErrWriteGrantDenied, true},
		"filenode2 raw":      {drpcerr.WithCode(errors.New("remote"), 805), true},
		"pubsub":             {pubsubproto.ErrGrantRequired, true},
		"filenode2 other":    {fileprotov2err.ErrForbidden, false},
		"spacesync other":    {spacesyncproto.ErrReceiptInvalid, false},
		"auth unexpected":    {ErrUnexpected, false},
	} {
		assert.Equal(t, tc.denied, IsGrantDenied(tc.err), name)
	}
}
