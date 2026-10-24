//go:build linux || darwin

package grants

import (
	"golang.org/x/sys/unix"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"
)

type deviceInfo struct {
	mode os.FileMode
	stat syscall.Stat_t
}

func (f deviceInfo) Name() string       { return "custom-gpu" }
func (f deviceInfo) Size() int64        { return 0 }
func (f deviceInfo) Mode() os.FileMode  { return f.mode }
func (f deviceInfo) ModTime() time.Time { return time.Time{} }
func (f deviceInfo) IsDir() bool        { return false }
func (f deviceInfo) Sys() any           { return &f.stat }

func TestNVIDIADeviceMajor(t *testing.T) {
	var nvidia syscall.Stat_t
	// Stat_t.Rdev differs in width between supported operating systems.
	nvidia.Rdev = 0
	for _, tc := range []struct {
		major uint32
		mode  os.FileMode
		want  bool
	}{
		{195, os.ModeDevice | os.ModeCharDevice, true},
		{195, os.ModeDevice, false},
		{226, os.ModeDevice | os.ModeCharDevice, false},
	} {
		// The unix device encoding helper returns uint64; reflect converts to
		// the platform's native Rdev field without a build-specific fixture.
		setRdev(&nvidia, unix.Mkdev(tc.major, 0))
		if got := isNVIDIADevice(deviceInfo{mode: tc.mode, stat: nvidia}); got != tc.want {
			t.Errorf("major %d mode %v: %v", tc.major, tc.mode, got)
		}
	}
}

func setRdev(st *syscall.Stat_t, value uint64) {
	f := reflect.ValueOf(st).Elem().FieldByName("Rdev")
	if f.Kind() >= reflect.Int && f.Kind() <= reflect.Int64 {
		f.SetInt(int64(value))
	} else {
		f.SetUint(value)
	}
}
