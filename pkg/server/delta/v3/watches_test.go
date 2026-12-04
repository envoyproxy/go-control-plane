package delta

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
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
		name        string
		held        map[string]string
		prior       map[string]string
		wantSuspect []string
		wantReset   []string
	}{
		{name: "no names"},
		{name: "no prior", held: map[string]string{"a": "v1", "b": "v1"}, wantReset: []string{"a", "b"}},
		{
			name:        "all prior",
			held:        map[string]string{"a": "v1", "b": "v1"},
			prior:       map[string]string{"a": "v0", "b": ""},
			wantSuspect: []string{"a", "b"},
		},
		{
			name:        "mixed",
			held:        map[string]string{"a": "v1", "b": "v1"},
			prior:       map[string]string{"a": "v0", "c": "v0"},
			wantSuspect: []string{"a"},
			wantReset:   []string{"b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suspect, reset := splitHeartbeatNames(tt.held, tt.prior)
			assert.ElementsMatch(t, tt.wantSuspect, suspect)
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
	answered := w.answer(i)
	assert.Equal(t, "5", answered.nonce)
	require.Len(t, w.pending, maxPending-3)
	assert.Equal(t, "6", w.pending[0].nonce)
	assert.Equal(t, -1, w.findPending("4"))

	// The last answer empties the list.
	w.answer(len(w.pending) - 1)
	assert.Nil(t, w.pending)
}

func TestWithoutSentAgain(t *testing.T) {
	held := map[string]string{"a": "v1", "b": "v1"}
	later := []pendingResponse{{held: map[string]string{"b": "v2"}}}

	assert.Equal(t, held, withoutSentAgain(held, nil))
	assert.Equal(t, map[string]string{"a": "v1"}, withoutSentAgain(held, later))
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, held, "the argument stays")
}

func TestDropHeartbeatsOf(t *testing.T) {
	w := watch{pending: []pendingResponse{
		{nonce: "1", held: map[string]string{"a": "v1"}, heartbeat: true},
		{nonce: "2", held: map[string]string{"a": "v1"}},
		{nonce: "3", held: map[string]string{"b": "v1"}, heartbeat: true},
	}}
	w.dropHeartbeatsOf(map[string]string{"a": "v0"})
	require.Len(t, w.pending, 2)
	assert.Equal(t, "2", w.pending[0].nonce, "an update stays")
	assert.Equal(t, "3", w.pending[1].nonce, "a heartbeat without the name stays")

	w.dropHeartbeatsOf(map[string]string{"x": "v0"})
	assert.Len(t, w.pending, 2, "no name in common")
}

func TestPatchLater(t *testing.T) {
	later := []pendingResponse{
		{held: map[string]string{"a": "heartbeat"}, heartbeat: true},
		{held: map[string]string{"a": "v2"}},
		{held: map[string]string{"a": "v3"}},
	}
	patchLater(map[string]string{"a": "v1"}, later)
	assert.Equal(t, "heartbeat", later[0].held["a"], "a heartbeat is not patched")
	assert.Equal(t, "v1", later[1].held["a"], "the first later update is patched")
	assert.Equal(t, "v3", later[2].held["a"], "the next update is not")
}

func TestHasUntracked(t *testing.T) {
	sub := stream.NewDeltaSubscription([]string{"a", "collection/*"}, nil, nil, false)
	wildcard := stream.NewDeltaSubscription(nil, nil, nil, true)

	assert.False(t, hasUntracked(sub, map[string]string{"a": "v1"}))
	assert.False(t, hasUntracked(sub, map[string]string{"a": "v1", "collection/x": "v1"}), "a prefix match tracks the name")
	assert.True(t, hasUntracked(sub, map[string]string{"a": "v1", "other": "v1"}))
	assert.False(t, hasUntracked(wildcard, map[string]string{"other": "v1"}))
}
