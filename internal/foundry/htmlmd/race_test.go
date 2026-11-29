//go:build race

package htmlmd

// raceDetector reports a test binary built with -race, in which this package's
// code runs some twenty times slower. See TestConversionCost.
const raceDetector = true
