package grants

// SetHostOSForTest makes grant parsing treat the host as goos so tests in
// other packages can exercise Linux-only grants on any host. Call the
// returned function (usually via t.Cleanup) to restore the real value.
// Production code must not call it.
func SetHostOSForTest(goos string) (restore func()) {
	old := hostOS
	hostOS = goos
	return func() { hostOS = old }
}
