package syncdeps

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/app"
)

type namedGate struct{}

func (namedGate) Init(*app.App) error { return nil }
func (namedGate) Name() string        { return CNameWriteGate }

type testGate struct{ namedGate }

func (testGate) AllowPeerWrite(context.Context, string, string) bool { return false }

func TestWriteGateOf(t *testing.T) {
	gate, err := WriteGateOf(new(app.App))
	require.NoError(t, err)
	assert.Nil(t, gate)

	a := new(app.App)
	a.Register(testGate{})
	gate, err = WriteGateOf(a)
	require.NoError(t, err)
	assert.Equal(t, testGate{}, gate)

	// a gate with another signature has the name and gates nothing
	a = new(app.App)
	a.Register(namedGate{})
	gate, err = WriteGateOf(a)
	require.ErrorContains(t, err, CNameWriteGate)
	assert.Nil(t, gate)
}
