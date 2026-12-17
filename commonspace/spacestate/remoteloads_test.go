package spacestate

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRemoteLoads(t *testing.T) {
	t.Run("nil holds nothing", func(t *testing.T) {
		var l *RemoteLoads
		end := l.Begin("id")
		assert.False(t, l.Has("id"))
		end()
	})
	t.Run("a zero value marks", func(t *testing.T) {
		var l RemoteLoads
		end := l.Begin("id")
		assert.True(t, l.Has("id"))
		end()
		assert.False(t, l.Has("id"))
	})
	t.Run("counts the loads of one tree", func(t *testing.T) {
		l := NewRemoteLoads()
		end1 := l.Begin("id")
		end2 := l.Begin("id")
		assert.True(t, l.Has("id"))
		assert.False(t, l.Has("other"))
		end1()
		end1()
		assert.True(t, l.Has("id"))
		end2()
		assert.False(t, l.Has("id"))
	})
}
