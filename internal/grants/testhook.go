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

// SetMemInfoForTest supplies Linux memory information when tests simulate
// a Linux host. Call the returned function via t.Cleanup to restore real I/O.
// Production code must not call it.
func SetMemInfoForTest(data string) (restore func()) {
	old := readMemInfo
	readMemInfo = func() ([]byte, error) { return []byte(data), nil }
	return func() { readMemInfo = old }
}

// SetHostUVForTest makes grant parsing find the host uv at path ("" means
// absent). Call the returned function via t.Cleanup to restore the lookup.
// Production code must not call it.
func SetHostUVForTest(path string) (restore func()) {
	old := hostUV
	hostUV = func() string { return path }
	return func() { hostUV = old }
}
