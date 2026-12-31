package logging

import "sync"

// Capture replaces every sink with one that keeps the records in memory and
// lowers the level to debug, so nothing is filtered. It returns a function
// that reports what has been logged since, and one that puts the previous
// sinks and level back. For tests:
//
//	entries, restore := logging.Capture()
//	defer restore()
//	…
//	if got := entries(); len(got) != 1 || got[0].Message != "tunnel started" { … }
func Capture() (entries func() []Entry, restore func()) {
	setupMu.Lock()
	defer setupMu.Unlock()

	c := &captureSink{}
	previous := root.sinks.Load()
	previousLevel := root.level.Level()
	previousLevels := root.levels.Load()
	root.setSinks(c)
	root.level.Set(-8) // below debug
	root.levels.Store(nil)

	return c.snapshot, func() {
		setupMu.Lock()
		defer setupMu.Unlock()
		root.sinks.Store(previous)
		root.level.Set(previousLevel)
		root.levels.Store(previousLevels)
	}
}

type captureSink struct {
	mu      sync.Mutex // guards entries
	entries []Entry
}

func (c *captureSink) Write(e Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, e)
}

func (c *captureSink) snapshot() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Entry(nil), c.entries...)
}

// Attr returns the value of the attribute key of the entry, and whether the
// entry has it.
func (e Entry) Attr(key string) (any, bool) {
	for _, a := range e.Attrs {
		if a.Key == key {
			return a.Value, true
		}
	}
	return nil, false
}
