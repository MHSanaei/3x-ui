package runtime

// SetSizeCapsForTest lowers the decoded-size caps, before the Remote is shared, so tests in
// other packages can overflow them without moving 64 MiB. Never call it in production.
func (r *Remote) SetSizeCapsForTest(responseBytes, aggregateBytes int64) {
	r.maxResponseBytes, r.maxSnapshotAggregateBytes = responseBytes, aggregateBytes
}
