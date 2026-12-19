package service

// SetGeofileUpstreamForTest makes repo the only upstream of fileName and returns the restore
// func, which waits for a download still in flight. Never call it in production.
func SetGeofileUpstreamForTest(fileName, repo, asset string) (restore func()) {
	original := geofileAllowlist
	geofileAllowlist = map[string]geofileEntry{fileName: {Repo: repo, Asset: asset, FileName: fileName}}
	return func() {
		xrayGeofileFetches.running.Wait()
		geofileAllowlist = original
	}
}
