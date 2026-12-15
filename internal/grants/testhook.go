package grants

import "errors"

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

// SetGPUInjectForTest makes Load use inject as config.toml [gpu] inject;
// an unknown value fails like an invalid config.
func SetGPUInjectForTest(inject string) (restore func()) {
	old := gpuInject
	gpuInject = func() (string, error) {
		if inject != "toolkit" && inject != "cdi" {
			return "", errors.New("gpu.inject must be \"toolkit\" or \"cdi\"")
		}
		return inject, nil
	}
	return func() { gpuInject = old }
}
