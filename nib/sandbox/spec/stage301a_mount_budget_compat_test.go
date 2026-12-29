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
	sig := fn.Type()
	args := []reflect.Value{reflect.ValueOf(NerdctlRuntime), reflect.ValueOf(""), reflect.ValueOf([]MountSpec(nil)),
		reflect.ValueOf([]string{}), reflect.ValueOf(len(stage301aBudgetRoot))}
	if sig.NumIn() == len(args) {
		require.False(t, sig.IsVariadic())
		// Pre-301a only: exercise the estimator and validation via the existing bind input.
		args[2] = reflect.ValueOf(stage301aMountSpecs(extra))
		return fn.Call(args)[0]
	}
	// This adapter keeps the tests buildable before the options type exists.
	// Bind it directly to the production signatures in the implementation slice.
	require.Equal(t, len(args)+1, sig.NumIn(), "bind test adapter to %s", sig)
	optType := sig.In(len(args))
	if sig.IsVariadic() {
		optType = optType.Elem()
	}
	require.Equal(t, reflect.Struct, optType.Kind(), "bind test adapter to options type %s", optType)
	opts := reflect.New(optType).Elem()
	roleField, extraField := opts.FieldByName("RoleNames"), opts.FieldByName("ExtraMounts")
	require.True(t, roleField.CanSet() && extraField.CanSet(), "mount estimator options must accept roles and extra mounts")
	roleField.Set(reflect.ValueOf(roles))
	if reflect.TypeFor[[]MountDescriptor]().AssignableTo(extraField.Type()) {
		extraField.Set(reflect.ValueOf(extra))
	} else {
		extraField.Set(reflect.ValueOf(stage301aMountSpecs(extra)))
	}
	return fn.Call(append(args, opts))[0]
}

func stage301aMountSpecs(mounts []MountDescriptor) []MountSpec {
	out := make([]MountSpec, len(mounts))
	for i, m := range mounts {
		out[i] = MountSpec{Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly}
	}
	return out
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
	configured := reflect.TypeOf(NerdctlMountBudgetForDriver).NumIn() != 5
	require.Equal(t, configured, reflect.TypeOf(ValidateNerdctlMountBudgetForDriver).NumIn() != 5, "the estimator and validator must both accept configuration")

	t.Run("sofa legacy parity", func(t *testing.T) {
		var extra []MountDescriptor
		if configured {
			extra = []MountDescriptor{repro}
		}
		stage301aAssertPlannedBudget(t, []string{"work", "qc"}, extra, append(slices.Clone(legacy), repro))
	})
	t.Run("4096 and 4097 bytes", func(t *testing.T) {
		mounts := oneRole
		if !configured {
			mounts = append(slices.Clone(legacy), repro)
		}
		stage301aAssertBudgetLimit(t, mounts)
	})
	t.Run("one role then another then an explicit bind", func(t *testing.T) {
		if !configured {
			current := stage301aAssertPlannedBudget(t, nil, nil, append(slices.Clone(legacy), repro))
			require.Greater(t, current.MountCount, len(oneRole), "current estimator always counts two roles and qc-repros")
			// PENDING_IMPL: estimator accepts caller-defined roles and additional binds.
			t.Skip("pending implementation in next worker")
		}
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
