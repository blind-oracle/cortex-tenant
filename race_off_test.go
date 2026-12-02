//go:build !race

package main

// raceEnabled tells if the tests run with the race detector, which inflates memory allocations.
const raceEnabled = false
