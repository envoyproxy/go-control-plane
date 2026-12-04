package cache

// defaultChangeLogLimit is the number of modified names a LinearCache remembers by default.
const defaultChangeLogLimit = 1 << 16

// linearRef identifies the state of a LinearCache at a version. A response from the cache gives
// it to a DeltaSubscription as the returned snapshot.
type linearRef struct {
	cache   *LinearCache
	version uint64
}

// asLinearRef returns v as a linearRef. It returns false if v is nil or has another type.
func asLinearRef(v any) (linearRef, bool) {
	ref, ok := v.(linearRef)
	return ref, ok
}

// changeLog remembers which resources the latest versions of a LinearCache modified. With it, the
// cache can find what changed since a version that a client is current with.
type changeLog struct {
	// limit is the maximum number of names the log keeps. A log with limit 0 keeps nothing.
	limit int
	// floor is the latest version that the log does not cover: it has all changes after floor.
	floor   uint64
	size    int
	entries []changeLogEntry
}

type changeLogEntry struct {
	version uint64
	names   []string
}

// record adds the names that version modified, and drops the oldest entries over the limit.
// Versions must be recorded in increasing order. The log keeps names.
func (l *changeLog) record(version uint64, names []string) {
	if len(names) == 0 {
		return
	}
	if len(names) > l.limit {
		l.entries, l.size, l.floor = nil, 0, version
		return
	}
	l.entries = append(l.entries, changeLogEntry{version: version, names: names})
	l.size += len(names)
	for l.size > l.limit {
		l.size -= len(l.entries[0].names)
		l.floor = l.entries[0].version
		l.entries[0] = changeLogEntry{}
		l.entries = l.entries[1:]
	}
}

// since returns the names modified by the versions after version, which can contain duplicates.
// It returns false if the log does not cover them all.
func (l *changeLog) since(version uint64) ([]string, bool) {
	if version < l.floor {
		return nil, false
	}
	var names []string
	for i := len(l.entries) - 1; i >= 0 && l.entries[i].version > version; i-- {
		names = append(names, l.entries[i].names...)
	}
	return names, true
}
