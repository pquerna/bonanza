package evaluation

// SetCoverDeepEntriesOfUnitsForTesting controls whether deep entries
// refer to the deep entries of units below them. Tests disable it as a
// negative control of lease coverage. The previous value is returned.
func SetCoverDeepEntriesOfUnitsForTesting(cover bool) bool {
	previous := coverDeepEntriesOfUnits
	coverDeepEntriesOfUnits = cover
	return previous
}
