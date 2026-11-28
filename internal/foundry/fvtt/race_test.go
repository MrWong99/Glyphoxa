//go:build race

package fvtt

// raceEnabled: under the race detector parsing is some ten times slower, so
// the tests that bound time loosen or skip that bound.
const raceEnabled = true
