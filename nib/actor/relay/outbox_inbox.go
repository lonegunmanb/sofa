package relay

import (
	"container/list"
	"sync"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

type outboxDeliveryState uint8

const (
	outboxDeliveryInFlight outboxDeliveryState = iota
	outboxDeliveryAccepted
	outboxDeliverySettled
)

type outboxInboxRecord struct {
	key     string
	state   outboxDeliveryState
	verdict protocol.AckVerdict
}

type outboxInboxDecision uint8

const (
	outboxInboxSkip outboxInboxDecision = iota
	outboxInboxDispatch
	outboxInboxSettleOnly
)

type outboxInboxClaim struct {
	decision outboxInboxDecision
	verdict  protocol.AckVerdict
}

// outboxInbox tracks durable sender/message outcomes in bounded FIFO memory.
// Target acceptance is remembered separately from sender settlement so a lost
// ACK retries AckOutbox without re-invoking an already accepted target.
type outboxInbox struct {
	mu       sync.Mutex
	capacity int
	entries  map[string]*list.Element
	order    *list.List
}

func newOutboxInbox(capacity int) *outboxInbox {
	if capacity <= 0 {
		capacity = defaultInboxCapacity
	}
	return &outboxInbox{
		capacity: capacity,
		entries:  make(map[string]*list.Element, capacity),
		order:    list.New(),
	}
}

func (i *outboxInbox) claim(key string) outboxInboxClaim {
	if i == nil || key == "" {
		return outboxInboxClaim{decision: outboxInboxDispatch}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if elem, ok := i.entries[key]; ok {
		record := elem.Value.(*outboxInboxRecord)
		switch record.state {
		case outboxDeliveryAccepted:
			record.state = outboxDeliveryInFlight
			return outboxInboxClaim{decision: outboxInboxSettleOnly, verdict: record.verdict}
		default:
			return outboxInboxClaim{decision: outboxInboxSkip}
		}
	}
	i.insertLocked(key, outboxDeliveryInFlight, "")
	return outboxInboxClaim{decision: outboxInboxDispatch}
}

func (i *outboxInbox) markAccepted(key string, verdict protocol.AckVerdict) {
	if i == nil || key == "" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if elem, ok := i.entries[key]; ok {
		record := elem.Value.(*outboxInboxRecord)
		record.state = outboxDeliveryAccepted
		record.verdict = verdict
	}
}

func (i *outboxInbox) markSettled(key string) {
	if i == nil || key == "" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if elem, ok := i.entries[key]; ok {
		record := elem.Value.(*outboxInboxRecord)
		record.state = outboxDeliverySettled
		record.verdict = ""
	}
}

func (i *outboxInbox) release(key string) {
	if i == nil || key == "" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	elem, ok := i.entries[key]
	if !ok {
		return
	}
	delete(i.entries, key)
	i.order.Remove(elem)
}

func (i *outboxInbox) insertLocked(key string, state outboxDeliveryState, verdict protocol.AckVerdict) {
	if len(i.entries) >= i.capacity {
		if oldest := i.order.Front(); oldest != nil {
			record := oldest.Value.(*outboxInboxRecord)
			delete(i.entries, record.key)
			i.order.Remove(oldest)
		}
	}
	record := &outboxInboxRecord{key: key, state: state, verdict: verdict}
	i.entries[key] = i.order.PushBack(record)
}
