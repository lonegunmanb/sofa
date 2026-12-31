package conformance

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

var (
	conformanceProbeOwner   = model.OwnerRef{Namespace: "conformance", Kind: "fixture", ID: "owner"}
	conformanceSiblingOwner = model.OwnerRef{Namespace: "conformance", Kind: "fixture", ID: "sibling"}
)

func verifyNotifierSequentialDuplicates(t *testing.T, f NotifierFixture) {
	t.Helper()
	owner := conformanceProbeOwner
	id, before, siblingBefore := seedDuplicateFixture(t, f, owner)
	receipt := roundTripTerminalReceipt(t, id, 1)
	panicked := deliverConformanceNotification(f, receipt, owner)
	if deliverConformanceNotification(f, receipt, owner) {
		panicked = true
	}
	if panicked {
		t.Errorf("terminal notifier panicked on sequential duplicate delivery")
	}
	assertDuplicateOutcome(t, f, owner, id, before, siblingBefore)
}

func verifyNotifierConcurrentDuplicates(t *testing.T, f NotifierFixture, options suiteOptions) {
	t.Helper()
	owner := conformanceProbeOwner
	owner.SubID = "concurrent"
	id, before, siblingBefore := seedDuplicateFixture(t, f, owner)
	receipt := roundTripTerminalReceipt(t, id, 1)
	panicked, completed := concurrentDuplicateDelivery(f, receipt, owner, options.timeout)
	if !completed {
		t.Errorf("concurrent duplicate delivery did not complete within %s", options.timeout)
		return
	}
	if panicked {
		t.Errorf("terminal notifier panicked on concurrent duplicate delivery")
	}
	assertDuplicateOutcome(t, f, owner, id, before, siblingBefore)
}

func verifyNotifierUnknownTask(t *testing.T, f NotifierFixture) {
	t.Helper()
	currentID := model.TaskID(conformanceProbeOwner, 2)
	unknownID := model.TaskID(conformanceProbeOwner, 3)
	siblingID := model.TaskID(conformanceSiblingOwner, 1)
	f.Activate(conformanceProbeOwner, currentID, 2)
	f.Activate(conformanceSiblingOwner, siblingID, 1)
	before := f.Snapshot(conformanceProbeOwner)
	siblingBefore := f.Snapshot(conformanceSiblingOwner)
	if before[currentID] != conformanceActiveObservation(2) || siblingBefore[siblingID] != conformanceActiveObservation(1) {
		t.Fatalf("unknown-task fixture did not seed active tasks: owner=%+v sibling=%+v", before, siblingBefore)
	}
	if _, registered := before[unknownID]; registered {
		t.Fatalf("unknown-task fixture ID %q is already registered", unknownID)
	}
	if deliverConformanceNotification(f, roundTripTerminalReceipt(t, unknownID, 3), conformanceProbeOwner) {
		t.Errorf("terminal notifier panicked on unknown task %q", unknownID)
	}
	if got := f.Snapshot(conformanceProbeOwner); !maps.Equal(got, before) {
		t.Errorf("unknown terminal delivery mutated owner state: got %+v, want %+v", got, before)
	}
	if got := f.Snapshot(conformanceSiblingOwner); !maps.Equal(got, siblingBefore) {
		t.Errorf("unknown terminal delivery mutated sibling owner state: got %+v, want %+v", got, siblingBefore)
	}
}

func verifyNotifierStaleGeneration(t *testing.T, f NotifierFixture) {
	t.Helper()
	oldID := model.TaskID(conformanceProbeOwner, 1)
	currentID := model.TaskID(conformanceProbeOwner, 2)
	siblingID := model.TaskID(conformanceSiblingOwner, 1)
	f.Activate(conformanceProbeOwner, oldID, 1)
	if got := f.Snapshot(conformanceProbeOwner)[oldID]; got != conformanceActiveObservation(1) {
		t.Fatalf("older generation was not registered without terminal effects: %+v", got)
	}
	f.Activate(conformanceSiblingOwner, siblingID, 1)
	f.Activate(conformanceProbeOwner, currentID, 2)
	before := f.Snapshot(conformanceProbeOwner)
	siblingBefore := f.Snapshot(conformanceSiblingOwner)
	if before[oldID] != conformanceActiveObservation(1) ||
		before[currentID] != conformanceActiveObservation(2) ||
		siblingBefore[siblingID] != conformanceActiveObservation(1) {
		t.Fatalf("stale-generation fixture did not seed active tasks: owner=%+v sibling=%+v", before, siblingBefore)
	}
	if deliverConformanceNotification(f, roundTripTerminalReceipt(t, oldID, 1), conformanceProbeOwner) {
		t.Errorf("terminal notifier panicked on stale generation receipt")
		return
	}
	if got := f.Snapshot(conformanceProbeOwner); !maps.Equal(got, before) {
		t.Errorf("stale generation receipt mutated owner state: got %+v, want %+v", got, before)
	}
	if got := f.Snapshot(conformanceSiblingOwner); !maps.Equal(got, siblingBefore) {
		t.Errorf("stale generation receipt mutated sibling owner: got %+v, want %+v", got, siblingBefore)
	}
	if deliverConformanceNotification(f, roundTripTerminalReceipt(t, currentID, 2), conformanceProbeOwner) {
		t.Errorf("terminal notifier panicked on current generation receipt")
		return
	}
	want := maps.Clone(before)
	want[currentID] = conformanceSettledObservation(2)
	if got := f.Snapshot(conformanceProbeOwner); !maps.Equal(got, want) {
		t.Errorf("current generation receipt result = %+v, want %+v", got, want)
	}
	if got := f.Snapshot(conformanceSiblingOwner); !maps.Equal(got, siblingBefore) {
		t.Errorf("current generation receipt mutated sibling owner: got %+v, want %+v", got, siblingBefore)
	}
}

func seedDuplicateFixture(t *testing.T, f NotifierFixture, owner model.OwnerRef) (id string, before, siblingBefore map[string]TaskObservation) {
	t.Helper()
	siblingID := model.TaskID(conformanceSiblingOwner, 1)
	f.Activate(conformanceSiblingOwner, siblingID, 1)
	id = model.TaskID(owner, 1)
	f.Activate(owner, id, 1)
	before = f.Snapshot(owner)
	siblingBefore = f.Snapshot(conformanceSiblingOwner)
	if before[id] != conformanceActiveObservation(1) || siblingBefore[siblingID] != conformanceActiveObservation(1) {
		t.Fatalf("duplicate fixture did not seed active tasks: owner=%+v sibling=%+v", before, siblingBefore)
	}
	return id, before, siblingBefore
}

func assertDuplicateOutcome(t *testing.T, f NotifierFixture, owner model.OwnerRef, id string, before, siblingBefore map[string]TaskObservation) {
	t.Helper()
	want := maps.Clone(before)
	want[id] = conformanceSettledObservation(1)
	if got := f.Snapshot(owner); !maps.Equal(got, want) {
		t.Errorf("duplicate terminal delivery result = %+v, want %+v", got, want)
	}
	if got := f.Snapshot(conformanceSiblingOwner); !maps.Equal(got, siblingBefore) {
		t.Errorf("duplicate terminal delivery changed sibling state: got %+v, want %+v", got, siblingBefore)
	}
}

func concurrentDuplicateDelivery(f NotifierFixture, receipt task.TerminalReceipt, owner model.OwnerRef, timeout time.Duration) (bool, bool) {
	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	done := make(chan bool, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			<-start
			done <- deliverConformanceNotification(f, receipt, owner)
		}()
	}
	<-ready
	<-ready
	close(start)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	panicked := false
	for range 2 {
		select {
		case result := <-done:
			panicked = panicked || result
		case <-timer.C:
			return panicked, false
		}
	}
	return panicked, true
}

func deliverConformanceNotification(f NotifierFixture, receipt task.TerminalReceipt, owner model.OwnerRef) (panicked bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicked = true
		}
	}()
	f.Notify(receipt, owner)
	return false
}

func roundTripTerminalReceipt(t *testing.T, id string, generation uint64) task.TerminalReceipt {
	t.Helper()
	receipt := task.TerminalReceipt{
		TaskID:     id,
		Generation: generation,
		Status:     model.TaskStatusSucceeded,
		FinishedAt: time.Unix(100, 0).UTC(),
	}
	var decoded task.TerminalReceipt
	if err := json.Unmarshal(marshalConformance(t, receipt), &decoded); err != nil {
		t.Fatalf("decode terminal receipt: %v", err)
	}
	return decoded
}

func conformanceActiveObservation(generation uint64) TaskObservation {
	return TaskObservation{Generation: generation, Status: model.TaskStatusRunning}
}

func conformanceSettledObservation(generation uint64) TaskObservation {
	return TaskObservation{Generation: generation, Status: model.TaskStatusSucceeded, TerminalEffects: 1}
}
