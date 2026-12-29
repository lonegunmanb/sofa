package spec

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The legacy estimator models /workspace using the execution-root length.
const stage301aBudgetRoot = "/stage301a/workspace"

func stage301aBaseMounts() []MountDescriptor {
	const root = stage301aBudgetRoot
	return []MountDescriptor{
		{Source: root + "/bundle", Target: "/.sofa/bundle", ReadOnly: true},
		{Source: root + "/imports", Target: "/.sofa/imports", ReadOnly: true},
		{Source: root + "/artifacts", Target: "/.sofa/artifacts"},
		{Source: root + "/skills", Target: "/.sofa/skills", ReadOnly: true},
		{Source: root + "/tools", Target: "/.sofa/tools", ReadOnly: true},
		{Source: root + "/tool-ipc", Target: "/.sofa/tool-ipc"},
		{Source: root + "/plugin-sock", Target: "/.sofa/plugin"},
		{Source: root, Target: "/workspace", ReadOnly: true},
	}
}

func stage301aBudgetAPI(t *testing.T, api any, roles []string, extra []MountDescriptor) reflect.Value {
	t.Helper()
	fn := reflect.ValueOf(api)
	require.Equal(t, 6, fn.Type().NumIn(), "bind test adapter to %s", fn.Type())
	require.Equal(t, reflect.TypeFor[NodeContainerMountOptions](), fn.Type().In(5), "bind test adapter to options type %s", fn.Type().In(5))
	opts := NodeContainerMountOptions{
		RoleNames:     roles,
		RoleMountRoot: "/.sofa",
		ExtraMounts:   extra,
	}
	args := []reflect.Value{
		reflect.ValueOf(NerdctlRuntime),
		reflect.ValueOf(""),
		reflect.ValueOf([]MountSpec(nil)),
		reflect.ValueOf([]string{}),
		reflect.ValueOf(len(stage301aBudgetRoot)),
		reflect.ValueOf(opts),
	}
	return fn.Call(args)[0]
}

func stage301aAssertPlannedBudget(t *testing.T, roles []string, extra, mounts []MountDescriptor) MountBudget {
	t.Helper()
	got := stage301aBudgetAPI(t, NerdctlMountBudgetForDriver, roles, extra).Interface().(MountBudget)
	want := RenderedNerdctlMountBudgetForDriver(NerdctlRuntime, "", mounts)
	require.Equal(t, len(mounts), got.MountCount)
	require.Equal(t, want, got)
	return got
}

func TestStage301aRoleNamesAndExtraMountsBudget(t *testing.T) {
	const root = stage301aBudgetRoot
	base := stage301aBaseMounts()
	work := []MountDescriptor{
		{Source: root + "/harness/work", Target: "/.sofa/harness/work", ReadOnly: true},
		{Source: root + "/work-session-store", Target: "/.sofa/session-store/work"},
	}
	oneRole := append(slices.Clone(base), work...)
	legacy := append(slices.Clone(oneRole),
		MountDescriptor{Source: root + "/harness/qc", Target: "/.sofa/harness/qc", ReadOnly: true},
		MountDescriptor{Source: root + "/qc-session-store", Target: "/.sofa/session-store/qc"},
	)
	repro := MountDescriptor{Source: root + "/qc-repros", Target: "/.sofa/qc-repros"}
	require.Equal(t, 6, reflect.TypeOf(NerdctlMountBudgetForDriver).NumIn())
	require.Equal(t, 6, reflect.TypeOf(ValidateNerdctlMountBudgetForDriver).NumIn())

	t.Run("sofa legacy parity", func(t *testing.T) {
		extra := []MountDescriptor{repro}
		stage301aAssertPlannedBudget(t, []string{"work", "qc"}, extra, append(slices.Clone(legacy), repro))
	})
	t.Run("4096 and 4097 bytes", func(t *testing.T) {
		stage301aAssertBudgetLimit(t, oneRole)
	})
	t.Run("one role then another then an explicit bind", func(t *testing.T) {
		stage301aAssertPlannedBudget(t, []string{"work"}, nil, oneRole)
		twoRoles := append(slices.Clone(oneRole),
			MountDescriptor{Source: root + "/harness/reporter", Target: "/.sofa/harness/reporter", ReadOnly: true},
			MountDescriptor{Source: root + "/reporter-session-store", Target: "/.sofa/session-store/reporter"},
		)
		roles := []string{"work", "reporter"}
		stage301aAssertPlannedBudget(t, roles, nil, twoRoles)
		reports := MountDescriptor{Source: "/tmp/reports", Target: "/reports", ReadOnly: true}
		stage301aAssertPlannedBudget(t, roles, []MountDescriptor{reports}, append(slices.Clone(twoRoles), reports))
	})
}

func stage301aAssertBudgetLimit(t *testing.T, mounts []MountDescriptor) {
	t.Helper()
	const limit = 4096
	extra := []MountDescriptor{{Source: "/m/", Target: "/reports"}}
	oracle := append(slices.Clone(mounts), extra[0])
	initial := RenderedNerdctlMountBudgetForDriver(NerdctlRuntime, "", oracle).LabelBytes
	require.Less(t, initial, limit)
	extra[0].Source += strings.Repeat("a", limit-initial)
	for _, n := range []int{4096, 4097} {
		oracle[len(oracle)-1] = extra[0]
		estimate := stage301aAssertPlannedBudget(t, []string{"work"}, extra, oracle)
		require.Equal(t, n, estimate.LabelBytes)
		validation := stage301aBudgetAPI(t, ValidateNerdctlMountBudgetForDriver, []string{"work"}, extra)
		if n == limit {
			require.True(t, validation.IsNil(), "4096 bytes must fit: %v", validation.Interface())
		} else {
			var exceeds *MountBudgetExceededError
			require.ErrorAs(t, validation.Interface().(error), &exceeds)
			require.Equal(t, n, exceeds.LabelBytes)
			require.Equal(t, limit, exceeds.Limit)
		}
		extra[0].Source += "a"
	}
}
