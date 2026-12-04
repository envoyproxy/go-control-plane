package delta

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeltaWatches(t *testing.T) {
	t.Run("watches response channels are properly closed when the watches are canceled", func(t *testing.T) {
		watches := newWatches()

		cancelCount := 0
		// create a few watches, and ensure that the cancel function are called and the channels are closed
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

func TestSplitHeartbeatNames(t *testing.T) {
	tests := []struct {
		name      string
		held      map[string]string
		prior     map[string]string
		wantStop  map[string]string
		wantReset []string
	}{
		{name: "no names"},
		{name: "no prior", held: map[string]string{"a": "v1", "b": "v1"}, wantReset: []string{"a", "b"}},
		{
			name:     "all prior",
			held:     map[string]string{"a": "v1", "b": "v1"},
			prior:    map[string]string{"a": "v0", "b": ""},
			wantStop: map[string]string{"a": "", "b": ""},
		},
		{
			name:      "mixed",
			held:      map[string]string{"a": "v1", "b": "v1"},
			prior:     map[string]string{"a": "v0", "c": "v0"},
			wantStop:  map[string]string{"a": ""},
			wantReset: []string{"b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stop, reset := splitHeartbeatNames(tt.held, tt.prior)
			assert.Equal(t, tt.wantStop, stop)
			assert.ElementsMatch(t, tt.wantReset, reset)
		})
	}
}
