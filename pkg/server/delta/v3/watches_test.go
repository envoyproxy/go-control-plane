package delta

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestWatchPending(t *testing.T) {
	var w watch
	assert.Equal(t, -1, w.findPending("1"))

	for i := 1; i <= maxPending+2; i++ {
		w.addPending(pendingResponse{nonce: strconv.Itoa(i)})
	}
	require.Len(t, w.pending, maxPending, "the list drops the oldest entries")
	assert.Equal(t, "3", w.pending[0].nonce)
	assert.Equal(t, -1, w.findPending("2"))
	assert.Equal(t, -1, w.findPending(""), "no nonce answers nothing")

	// An answer drops the response and all earlier ones.
	i := w.findPending("5")
	require.Equal(t, 2, i)
	answered, later := w.answer(i)
	assert.Equal(t, "5", answered.nonce)
	require.Len(t, later, maxPending-3)
	assert.Equal(t, "6", later[0].nonce)
	assert.Equal(t, -1, w.findPending("4"))

	// The last answer empties the list.
	_, later = w.answer(len(w.pending) - 1)
	assert.Empty(t, later)
	assert.Nil(t, w.pending)
}

func TestWithoutSentAgain(t *testing.T) {
	held := map[string]string{"a": "v1", "b": "v1"}
	later := []pendingResponse{{held: map[string]string{"b": "v2"}}}

	assert.Equal(t, held, withoutSentAgain(held, nil))
	assert.Equal(t, map[string]string{"a": "v1"}, withoutSentAgain(held, later))
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, held, "the argument stays")
}
