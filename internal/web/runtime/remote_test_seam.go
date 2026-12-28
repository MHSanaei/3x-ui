package runtime

// SetRemoteSizeCapsForTest lowers r's decoded-size caps, before r is shared, so tests in
// other packages can overflow them without moving 64 MiB. Never call it in production.
func SetRemoteSizeCapsForTest(r *Remote, responseBytes, aggregateBytes int64) {
	r.maxResponseBytes, r.maxSnapshotAggregateBytes = responseBytes, aggregateBytes
}
