package domain

// What the storage report says about a SnapRAID array that is whole but needs
// a hand. The alert uses the same words, so one condition reads as one.
const (
	SnapRAIDOutOfDate = "SnapRAID parity is out of date. Run a sync."
	SnapRAIDUnchecked = "SnapRAID parity could not be checked"
)
