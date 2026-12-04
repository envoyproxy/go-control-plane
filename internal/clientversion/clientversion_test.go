package clientversion

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOf(t *testing.T) {
	held := map[string]string{"a": "v1", "c": ""}
	returned := map[string]string{"a": "v2", "b": "v2", "c": "v2"}

	tests := []struct {
		name     string
		held     map[string]string
		returned map[string]string
		resource string
		want     string
	}{
		{name: "held version", held: held, returned: returned, resource: "a", want: "v1"},
		{name: "returned version", held: held, returned: returned, resource: "b", want: "v2"},
		{name: "held empty version", held: held, returned: returned, resource: "c", want: ""},
		{name: "unknown name", held: held, returned: returned, resource: "d", want: ""},
		{name: "nil held map", held: nil, returned: returned, resource: "a", want: "v2"},
		{name: "nil maps", held: nil, returned: nil, resource: "a", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Of(tt.held, tt.returned, tt.resource))
		})
	}
}

func TestHeartbeat(t *testing.T) {
	held := map[string]string{"a": "v1", "c": "", "e": "v2"}
	returned := map[string]string{"a": "v2", "b": "v2", "c": "v2", "d": "v1", "e": "v2"}

	tests := []struct {
		name        string
		held        map[string]string
		resource    string
		wantVersion string
		wantSend    bool
	}{
		{name: "held version", held: held, resource: "a", wantVersion: "v1", wantSend: true},
		{name: "held version equal to the current one", held: held, resource: "e", wantVersion: "v2", wantSend: true},
		{name: "held empty version", held: held, resource: "c"},
		{name: "current returned version", held: held, resource: "b", wantVersion: "v2", wantSend: true},
		{name: "old returned version", held: held, resource: "d"},
		{name: "unknown name", held: held, resource: "f"},
		{name: "nil held map", held: nil, resource: "b", wantVersion: "v2", wantSend: true},
		{name: "nil held map and old version", held: nil, resource: "d"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version, send := Heartbeat(tt.held, returned, "v2", tt.resource)
			assert.Equal(t, tt.wantVersion, version)
			assert.Equal(t, tt.wantSend, send)
		})
	}
}
