package domain

type txLog struct {
	undo   []func()
	active bool
}

func newTxLog() *txLog { return &txLog{} }

func txReset(l *txLog) {
	if l == nil {
		return
	}
	l.undo = nil
	l.active = true
}

func txRecord(l *txLog, fn func()) {
	if l == nil || !l.active {
		return
	}
	l.undo = append(l.undo, fn)
}

func txRollback(l *txLog) {
	if l == nil {
		return
	}
	for i := len(l.undo) - 1; i >= 0; i-- {
		l.undo[i]()
	}
	l.undo = nil
	l.active = false
}

func txCommit(l *txLog) {
	if l == nil {
		return
	}
	l.undo = nil
	l.active = false
}

func stateAttachTx(s *State, tx *txLog) {
	s.tx = tx
	s.Completed.tx = tx
	s.PauseHandoffs.tx = tx
}

func stateSetDraining(s *State, value bool) {
	old := s.Draining
	txRecord(s.tx, func() {
		s.Draining = old
	})
	s.Draining = value
}

func stateSetActive(s *State, key string, entry ActiveEntry) {
	if s.Active == nil {
		s.Active = make(map[string]ActiveEntry)
	}
	target := s.Active
	old, existed := target[key]
	txRecord(s.tx, func() {
		if existed {
			target[key] = old
		} else {
			delete(target, key)
		}
	})
	target[key] = entry
}

func stateDeleteActive(s *State, key string) {
	if s.Active == nil {
		return
	}
	target := s.Active
	old, existed := target[key]
	if !existed {
		return
	}
	txRecord(s.tx, func() {
		target[key] = old
	})
	delete(target, key)
}

func stateIncExecCount(s *State, key string) {
	if s.ExecCount == nil {
		s.ExecCount = make(map[string]int)
	}
	target := s.ExecCount
	old, existed := target[key]
	txRecord(s.tx, func() {
		if existed {
			target[key] = old
		} else {
			delete(target, key)
		}
	})
	target[key] = old + 1
}

func stateDeleteExecCount(s *State, key string) {
	if s.ExecCount == nil {
		return
	}
	target := s.ExecCount
	old, existed := target[key]
	if !existed {
		return
	}
	txRecord(s.tx, func() {
		target[key] = old
	})
	delete(target, key)
}

func completedSetByLease(l *CompletedLedger, key string, slot int) {
	if l.byLease == nil {
		l.byLease = make(map[string]int)
	}
	target := l.byLease
	old, existed := target[key]
	txRecord(l.tx, func() {
		if existed {
			target[key] = old
		} else {
			delete(target, key)
		}
	})
	target[key] = slot
}

func completedDeleteByLease(l *CompletedLedger, key string) {
	if l.byLease == nil {
		return
	}
	target := l.byLease
	old, existed := target[key]
	if !existed {
		return
	}
	txRecord(l.tx, func() {
		target[key] = old
	})
	delete(target, key)
}

func completedSetByAttempt(l *CompletedLedger, key AttemptIdentity, slot int) {
	if l.byAttempt == nil {
		l.byAttempt = make(map[AttemptIdentity]int)
	}
	target := l.byAttempt
	old, existed := target[key]
	txRecord(l.tx, func() {
		if existed {
			target[key] = old
		} else {
			delete(target, key)
		}
	})
	target[key] = slot
}

func completedDeleteByAttempt(l *CompletedLedger, key AttemptIdentity) {
	if l.byAttempt == nil {
		return
	}
	target := l.byAttempt
	old, existed := target[key]
	if !existed {
		return
	}
	txRecord(l.tx, func() {
		target[key] = old
	})
	delete(target, key)
}

func completedSetRecord(l *CompletedLedger, slot int, rec CompletedRecord) {
	records := l.Records
	old := records[slot]
	txRecord(l.tx, func() {
		records[slot] = old
	})
	records[slot] = rec
}

func pauseHandoffSetByKey(l *PauseHandoffLedger, key PauseHandoffKey, pos int) {
	if l.byKey == nil {
		l.byKey = make(map[PauseHandoffKey]int)
	}
	target := l.byKey
	old, existed := target[key]
	txRecord(l.tx, func() {
		if existed {
			target[key] = old
		} else {
			delete(target, key)
		}
	})
	target[key] = pos
}

func pauseHandoffDeleteByKey(l *PauseHandoffLedger, key PauseHandoffKey) {
	if l.byKey == nil {
		return
	}
	target := l.byKey
	old, existed := target[key]
	if !existed {
		return
	}
	txRecord(l.tx, func() {
		target[key] = old
	})
	delete(target, key)
}
