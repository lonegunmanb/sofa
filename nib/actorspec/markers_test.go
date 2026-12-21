package actorspec_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

// Compile-time assertions binding every frozen marker to its exact signature
// from docs/stage9/model-driven-actor-codegen-design.md §3.1. Any drift breaks
// this file at compile time, before a downstream slice can silently call the
// wrong shape.
var (
	_ actorspec.Domain  = actorDomain{}
	_ actorspec.Effects = actorEffects{}

	_ func(*actorspec.Ctx, bool)                                   = (*actorspec.Ctx).Require
	_ func(*actorspec.Ctx, bool)                                   = (*actorspec.Ctx).BranchRequire
	_ func(*actorspec.Ctx)                                         = (*actorspec.Ctx).SingleFlight
	_ func(*actorspec.Ctx, string, string, string, string, ...any) = (*actorspec.Ctx).Emit
	_ func(*actorspec.Ctx, string, string)                         = (*actorspec.Ctx).WakeSelf
	_ func(*actorspec.Ctx, string, time.Duration, ...any)          = (*actorspec.Ctx).ScheduleReminder
	_ func(*actorspec.Ctx, string)                                 = (*actorspec.Ctx).CancelReminder

	_ func(int, ...error) int            = actorspec.Eval[int]
	_ func(string) string                = actorspec.PinID[string]
	_ func([]string, string) bool        = actorspec.SetHas[string]
	_ func([]string) int                 = actorspec.SetLen[string]
	_ func(*[]string, string)            = actorspec.SetAdd[string]
	_ func(*[]string, string)            = actorspec.SetDel[string]
	_ func([]string) int                 = actorspec.SeqLen[string]
	_ func([]string, string) bool        = actorspec.SeqHas[string]
	_ func([]string) string              = actorspec.SeqHead[string]
	_ func([]string) string              = actorspec.SetPeek[string]
	_ func() *string                     = actorspec.DomainResp[*string]
	_ func([]string) []string            = actorspec.SeqTail[string]
	_ func([]string, string) []string    = actorspec.SeqAppend[string]
	_ func(string, []string) []string    = actorspec.SeqPrepend[string]
	_ func([]string, string) []string    = actorspec.SeqRemove[string]
	_ func(map[string]int, string) int   = actorspec.MapGet[string, int]
	_ func(*map[string]int, string, int) = actorspec.MapSet[string, int]
	_ func(*map[string]int)              = actorspec.MapReset[string, int]
	_ func(bool, bool) bool              = actorspec.Implies
	_ func() bool                        = actorspec.OutboxEmpty
)

type actorDomain struct{}

func (actorDomain) IsActorDomain() {}

type actorEffects struct{}

func (actorEffects) IsActorEffects() {}

// TestMapSet_MarkerTakesMapPointer proves the frozen marker shape compiles for
// the punned registry call form used by slice 128 and stays behaviour-free.
func TestMapSet_MarkerTakesMapPointer(t *testing.T) {
	ctrl := map[string]string{}
	actorspec.MapSet(&ctrl, "w", "HEALTHY")
	assert.Empty(t, ctrl, "the marker must stay behaviour-free")
}

func TestMapReset_MarkerTakesMapPointer(t *testing.T) {
	ctrl := map[string]string{"w": "HEALTHY"}
	actorspec.MapReset(&ctrl)
	assert.Equal(t, map[string]string{"w": "HEALTHY"}, ctrl, "the marker must stay behaviour-free")
}

func TestSetPrimitives_PointerFormMutatesInPlace(t *testing.T) {
	set := []string{}
	actorspec.SetAdd(&set, "b")
	actorspec.SetAdd(&set, "a")
	actorspec.SetAdd(&set, "a")
	assert.Equal(t, []string{"a", "b"}, set)
	actorspec.SetDel(&set, "b")
	assert.Equal(t, []string{"a"}, set)
}

func TestSeqPrimitives_ArePure(t *testing.T) {
	seq := []string{"a", "b"}
	tail := actorspec.SeqTail(seq)
	assert.Equal(t, []string{"b"}, tail)
	assert.Equal(t, []string{"a", "b"}, seq, "SeqTail must not mutate its input")
}

// TestSetPeek_ReturnsHeadOrZero proves the set peek marker really reads the first
// element so the generated actor and the TLA+ model agree on which claim a flush
// loop observes.
func TestSetPeek_ReturnsHeadOrZero(t *testing.T) {
	assert.Equal(t, "release-1", actorspec.SetPeek([]string{"release-1", "release-2"}))
	assert.Equal(t, "", actorspec.SetPeek([]string{}))
	assert.Equal(t, "", actorspec.SetPeek[string](nil))
}

// TestDomainResp_ReturnsZeroValue proves the response marker declares the shape
// without inventing payload: the generator substitutes the Domain response, so
// the Go body must never be the source of truth.
func TestDomainResp_ReturnsZeroValue(t *testing.T) {
	assert.Nil(t, actorspec.DomainResp[*string]())
	assert.Equal(t, 0, actorspec.DomainResp[int]())
}
