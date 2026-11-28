//go:build race

package foundry_test

// raceEnabled: under the race detector converting text is some twenty times
// slower, so the tests that bound time skip that bound and the ones that
// convert megabytes convert fewer.
const raceEnabled = true
