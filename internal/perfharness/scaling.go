package perfharness

// StatementsGrow allows a fixed difference for optional window hydration
// batches (for example, a page with credits or images on only one scale).
// The allowance is independent of both catalogue size and baseline work.
func StatementsGrow(small, large int64) bool {
	const windowBatchSlack = 4
	return large-small > windowBatchSlack
}
