package container

import (
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"strings"
	"testing"
)

func TestLegacyUnversionedDescription(t *testing.T) {
	o := oldContainer{record: envstate.Generation{CompatEpoch: 2}}
	if got := o.describe(); !strings.Contains(got, "unversioned (epoch 2)") || strings.Contains(got, "e2-r0") {
		t.Fatal(got)
	}
	o.record.Revision = 5
	if got := o.describe(); !strings.Contains(got, "e2-r5") {
		t.Fatal(got)
	}
}
