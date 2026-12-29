package spec

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestQCR1ResolvedExtraVolumeBudget(t *testing.T) {
	const hostPathBytes = 110
	resolvedCache := MountDescriptor{
		Source:     "/var/lib/nerdctl/volumes/default/cache/_data",
		Target:     "/cache",
		Volume:     true,
		VolumeName: "cache",
	}

	// Adding a resolved named volume to an existing non-empty mount list must add exactly the
	// same number of bytes to the estimator as to the rendered nerdctl/mounts encoding. The QC
	// repro's 4102 expectation double-counted len("nerdctl/mounts")=14; exact parity is 4088.
	sentinel := MountDescriptor{Source: "/sentinel", Target: "/sentinel"}
	renderedOne := RenderedNerdctlMountBudgetForDriver(NerdctlRuntime, "", []MountDescriptor{sentinel})
	renderedTwo := RenderedNerdctlMountBudgetForDriver(NerdctlRuntime, "", []MountDescriptor{sentinel, resolvedCache})
	renderedVolumeDelta := renderedTwo.LabelBytes - renderedOne.LabelBytes

	for _, tc := range []struct {
		count      int
		wantLabel  int
		wantExceed bool
	}{
		{count: 7, wantLabel: 3842},
		{count: 8, wantLabel: 4088},
		{count: 9, wantLabel: 4334, wantExceed: true},
	} {
		t.Run(fmt.Sprintf("%d writable paths", tc.count), func(t *testing.T) {
			writable := qcr1WritablePaths(tc.count)
			base := NerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, NodeContainerMountOptions{})
			opts := NodeContainerMountOptions{ExtraMounts: []MountDescriptor{resolvedCache}}
			got := NerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, opts)
			if delta := got.LabelBytes - base.LabelBytes; delta != renderedVolumeDelta {
				t.Fatalf("estimated volume delta = %d; rendered volume delta = %d", delta, renderedVolumeDelta)
			}
			if got.LabelBytes != tc.wantLabel {
				t.Fatalf("estimated label = %d; want exact %d", got.LabelBytes, tc.wantLabel)
			}
			err := ValidateNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, opts)
			if tc.wantExceed {
				var exceeded *MountBudgetExceededError
				if !errors.As(err, &exceeded) || exceeded.LabelBytes != tc.wantLabel {
					t.Fatalf("validation error = %v; want MountBudgetExceededError at %d bytes", err, tc.wantLabel)
				}
			} else if err != nil {
				t.Fatalf("validation error = %v; want nil at %d bytes", err, tc.wantLabel)
			}
		})
	}

	t.Run("exact 4096 and 4097 byte boundary", func(t *testing.T) {
		writable := qcr1WritablePaths(8)
		opts := NodeContainerMountOptions{ExtraMounts: []MountDescriptor{resolvedCache}}
		initial := NerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, opts).LabelBytes
		if initial >= ContainerdMountLabelByteLimit {
			t.Fatalf("initial label = %d; must start below the limit", initial)
		}
		tuned := resolvedCache
		tuned.Source += strings.Repeat("a", ContainerdMountLabelByteLimit-initial)
		for _, want := range []int{ContainerdMountLabelByteLimit, ContainerdMountLabelByteLimit + 1} {
			opts.ExtraMounts = []MountDescriptor{tuned}
			got := NerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, opts)
			if got.LabelBytes != want {
				t.Fatalf("estimated label = %d; want %d", got.LabelBytes, want)
			}
			err := ValidateNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, opts)
			if want == ContainerdMountLabelByteLimit {
				if err != nil {
					t.Fatalf("validation at %d bytes = %v; want nil", want, err)
				}
			} else {
				var exceeded *MountBudgetExceededError
				if !errors.As(err, &exceeded) || exceeded.LabelBytes != want {
					t.Fatalf("validation at %d bytes = %v; want MountBudgetExceededError", want, err)
				}
			}
			tuned.Source += "a"
		}
	})

	t.Run("legacy volume-name-only descriptor", func(t *testing.T) {
		legacy := MountDescriptor{Source: "cache", Target: "/cache", Volume: true}
		writable := qcr1WritablePaths(7)
		base := NerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, NodeContainerMountOptions{})
		got := NerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, writable, hostPathBytes, NodeContainerMountOptions{
			ExtraMounts: []MountDescriptor{legacy},
		})
		renderedOne := RenderedNerdctlMountBudgetForDriver(NerdctlRuntime, "", []MountDescriptor{sentinel})
		renderedTwo := RenderedNerdctlMountBudgetForDriver(NerdctlRuntime, "", []MountDescriptor{sentinel, legacy})
		wantDelta := renderedTwo.LabelBytes - renderedOne.LabelBytes
		if delta := got.LabelBytes - base.LabelBytes; delta != wantDelta {
			t.Fatalf("legacy volume-name-only delta = %d; rendered delta = %d", delta, wantDelta)
		}
	})
}

func qcr1WritablePaths(count int) []string {
	writable := make([]string, count)
	for i := range writable {
		writable[i] = strings.Repeat(string(rune('a'+i)), 20)
	}
	return writable
}
