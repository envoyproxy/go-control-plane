// Package clientversion holds the rules for the version of a resource that a client
// holds.
package clientversion

// Heartbeat returns the version that a heartbeat for the resource name carries, and
// whether the cache sends a heartbeat for it. The current argument is the current
// version of the resource.
//
// If held has an entry for name, the heartbeat carries the held version. A held version
// "" means that the client holds no version, so the cache sends no heartbeat. If held
// has no entry, the cache sends a heartbeat only if the returned version is the current
// version.
func Heartbeat(held, returned map[string]string, current, name string) (string, bool) {
	version, isHeld := held[name]
	if !isHeld {
		version = returned[name]
	}
	if version == "" {
		return "", false
	}
	if !isHeld && version != current {
		return "", false
	}
	return version, true
}
