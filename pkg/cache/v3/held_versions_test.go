package cache

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// This package imports the stream package in its tests. Thus, the stream package
// cannot import this package. This file makes sure at compile time that
// stream.Subscription and *stream.Subscription implement HeldVersionsSubscription.
var (
	_ HeldVersionsSubscription = stream.Subscription{}
	_ HeldVersionsSubscription = (*stream.Subscription)(nil)
)

// returnedOnlySubscription implements Subscription but not HeldVersionsSubscription.
type returnedOnlySubscription struct {
	Subscription
	returned map[string]string
}

func (s returnedOnlySubscription) ReturnedResources() map[string]string { return s.returned }

func TestHeldVersionsOf(t *testing.T) {
	sub := stream.NewDeltaSubscription(nil, nil, map[string]string{"a": "v2", "b": "v2"}, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1", "c": ""})
	assert.Equal(t, map[string]string{"a": "v1", "c": ""}, heldVersionsOf(sub))

	plain := returnedOnlySubscription{returned: map[string]string{"a": "v3"}}
	assert.Nil(t, heldVersionsOf(plain), "no held versions interface")
}
