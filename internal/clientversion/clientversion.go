// Package clientversion holds the rule for the version of a resource that a client holds.
package clientversion

// Of returns the version of the resource name that the client holds. It is the held
// version if held has an entry for name, else the returned version. An empty result
// means that the client holds no version.
func Of(held, returned map[string]string, name string) string {
	if version, ok := held[name]; ok {
		return version
	}
	return returned[name]
}
