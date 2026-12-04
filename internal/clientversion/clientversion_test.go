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
