package sotw

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
)

// A response of a released custom watch must never reach the stream loop, otherwise it could
// follow, and roll back, the response of the watch that replaced it.
func TestReleasedCustomWatchNeverDeliversStaleResponse(t *testing.T) {
	r := newADSResponses()
	defer close(r.done)

	// The test goroutine plays the stream loop: it is the only receiver, and it receives only
	// once release returned, as the loop does when it goes back to its select.
	delivered := 0
	for range 200 {
		ch, release := r.channel("type.example.com/Custom")
		ch <- &cache.RawResponse{}
		release()

		timer := time.NewTimer(time.Millisecond)
		select {
		case <-r.custom:
			delivered++
		case <-timer.C:
		}
		timer.Stop()
	}
	require.Zero(t, delivered)
}
