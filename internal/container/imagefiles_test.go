package container

import (
	"strings"
	"testing"
)

func TestExpectedImageFiles(t *testing.T) {
	gpu := []DeviceRequest{{Count: -1, Capabilities: [][]string{{"gpu"}}}}
	for name, tc := range map[string]struct {
		c    Info
		want []string
	}{
		"plain":      {Info{}, []string{ProfileScript}},
		"gpu":        {Info{DeviceRequests: &gpu}, []string{ProfileScript, CUDALinkerConf}},
		"cuda label": {Info{Labels: map[string]string{LabelCUDA: "/usr/local/cuda-13.2"}}, []string{ProfileScript, CUDALinkerConf}},
	} {
		if got := expectedImageFiles(tc.c); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestImageFileWarnings(t *testing.T) {
	if w := imageFileWarnings(""); len(w) != 0 {
		t.Fatalf("all present: %v", w)
	}
	w := imageFileWarnings(ProfileScript + "\n" + CUDALinkerConf + "\nunexpected\n")
	if len(w) != 2 || !strings.HasPrefix(w[0], ProfileScript) || !strings.HasPrefix(w[1], CUDALinkerConf) {
		t.Fatalf("warnings: %q", w)
	}
	for _, s := range w {
		if !strings.Contains(s, "run `agentbox upgrade`") || strings.Contains(s, "agentbox reset") {
			t.Errorf("does not point at upgrade only: %q", s)
		}
	}
}
