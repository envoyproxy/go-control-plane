package delta

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeltaWatches(t *testing.T) {
	t.Run("Cancel calls the cancel function of each watch", func(t *testing.T) {
		watches := newWatches()

		cancelCount := 0
		// Create a few watches, and check that Cancel calls each cancel function.
		for i := range 5 {
			newWatch := watch{}
			if i%2 == 0 {
				newWatch.cancel = func() { cancelCount++ }
			}

			watches.deltaWatches[strconv.Itoa(i)] = newWatch
		}

		watches.Cancel()

		assert.Equal(t, 3, cancelCount)
	})
}
