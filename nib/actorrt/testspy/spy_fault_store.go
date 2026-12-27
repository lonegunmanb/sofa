package testspy

import (
	"context"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/dapr/go-sdk/actor"
)

// SpyFaultStore decorates an actor.StateManagerContext with atomic read/write
// counters and one-shot fault injection. Set, Add, SetWithTTL, Remove, Contains,
// and Flush pass straight through to the wrapped state manager.
type SpyFaultStore struct {
	actor.StateManagerContext

	// Reads counts successful Get calls delegated to the wrapped store.
	Reads atomic.Int64
	// Writes counts successful Save calls delegated to the wrapped store.
	Writes atomic.Int64
	// BytesRead counts the raw bytes materialized into successful Get replies.
	// Aggregate accounting is bounded to maxByteCountDepth nested levels, so
	// leaves deeper than that limit are omitted; treat it as a bounded measure
	// for deeply nested state. Primitive raw string and byte slice accounting
	// are unaffected.
	BytesRead atomic.Int64

	mu        sync.Mutex
	failGets  []error
	failSaves []error
}

var _ actor.StateManagerContext = (*SpyFaultStore)(nil)

// WrapStateManagerWithSpyAndFaults returns a decorator around sm. Get and Save
// are counted and fault-injectable; every other StateManagerContext method is
// forwarded unchanged.
func WrapStateManagerWithSpyAndFaults(sm actor.StateManagerContext) *SpyFaultStore {
	return &SpyFaultStore{StateManagerContext: sm}
}

// Get delegates to the wrapped store unless a one-shot Get fault is pending.
// Only successful downstream reads update Reads and BytesRead.
func (s *SpyFaultStore) Get(ctx context.Context, stateName string, reply any) error {
	if err := s.consumeFault(&s.failGets); err != nil {
		return err
	}
	if err := s.StateManagerContext.Get(ctx, stateName, reply); err != nil {
		return err
	}
	s.Reads.Add(1)
	s.BytesRead.Add(replyByteCount(reply))
	return nil
}

// Save delegates to the wrapped store unless a one-shot Save fault is pending.
// Only successful downstream saves update Writes.
func (s *SpyFaultStore) Save(ctx context.Context) error {
	if err := s.consumeFault(&s.failSaves); err != nil {
		return err
	}
	if err := s.StateManagerContext.Save(ctx); err != nil {
		return err
	}
	s.Writes.Add(1)
	return nil
}

// FailNextGet arms a one-shot error for the next Get call. Nil errors are ignored.
func (s *SpyFaultStore) FailNextGet(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.failGets = append(s.failGets, err)
	s.mu.Unlock()
}

// FailNextSave arms a one-shot error for the next Save call. Nil errors are ignored.
func (s *SpyFaultStore) FailNextSave(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.failSaves = append(s.failSaves, err)
	s.mu.Unlock()
}

// Reset zeroes all counters and clears every pending fault without touching the
// wrapped store's durable state.
func (s *SpyFaultStore) Reset() {
	s.Reads.Store(0)
	s.Writes.Store(0)
	s.BytesRead.Store(0)
	s.mu.Lock()
	s.failGets = nil
	s.failSaves = nil
	s.mu.Unlock()
}

func (s *SpyFaultStore) consumeFault(queue *[]error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(*queue) == 0 {
		return nil
	}
	err := (*queue)[0]
	*queue = (*queue)[1:]
	if len(*queue) == 0 {
		*queue = nil
	}
	return err
}

const maxByteCountDepth = 16

func replyByteCount(reply any) int64 {
	if reply == nil {
		return 0
	}
	return valueByteCount(reflect.ValueOf(reply), 0)
}

func valueByteCount(v reflect.Value, depth int) int64 {
	if !v.IsValid() || depth > maxByteCountDepth {
		return 0
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return 0
		}
		return valueByteCount(v.Elem(), depth+1)
	case reflect.String:
		return int64(v.Len())
	case reflect.Slice:
		if v.IsNil() {
			return 0
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return int64(v.Len())
		}
		return aggregateByteCount(v, depth)
	case reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return int64(v.Len())
		}
		return aggregateByteCount(v, depth)
	case reflect.Map:
		var total int64
		iter := v.MapRange()
		for iter.Next() {
			total += valueByteCount(iter.Key(), depth+1)
			total += valueByteCount(iter.Value(), depth+1)
		}
		return total
	case reflect.Struct:
		var total int64
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				total += valueByteCount(v.Field(i), depth+1)
			}
		}
		return total
	case reflect.Bool:
		return 1
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return primitiveByteCount(v.Kind())
	default:
		return 0
	}
}

func primitiveByteCount(kind reflect.Kind) int64 {
	switch kind {
	case reflect.Int8, reflect.Uint8:
		return 1
	case reflect.Int16, reflect.Uint16:
		return 2
	case reflect.Int32, reflect.Uint32, reflect.Float32:
		return 4
	case reflect.Int64, reflect.Uint64, reflect.Float64, reflect.Complex64:
		return 8
	case reflect.Complex128:
		return 16
	case reflect.Int, reflect.Uint, reflect.Uintptr:
		if strconv.IntSize == 64 {
			return 8
		}
		return 4
	default:
		return 0
	}
}

func aggregateByteCount(v reflect.Value, depth int) int64 {
	var total int64
	for i := 0; i < v.Len(); i++ {
		total += valueByteCount(v.Index(i), depth+1)
	}
	return total
}
