//go:build race

package redact

// raceDetector says that the tests run under the race detector, which makes
// the scanner several times slower.
const raceDetector = true
