package session

import (
	"errors"
	"sync"
)

// QCLedger is the generic cross-round QC issue ledger consumed by the session
// runner and the built-in QC protocol tools. The concrete implementation stays
// in the product layer (sofa keeps internal/session.QCLedger).
type QCLedger interface {
	Criteria() map[string]string
	SetCurrentRound(round int)
	OpenIssues(inputs []QCIssueInput) ([]QCIssue, error)
	UpdateIssueHint(id, repairHint string) (QCIssue, error)
	ResolveIssues(ids []string, resolutionEvidence string) ([]QCIssue, error)
	SubmitVerdict(decision, summary string) (QCVerdict, error)
	OpenIssuesSnapshot() []QCIssue
	OpenBlockerIssuesSnapshot() []QCIssue
	AllIssues() []QCIssue
	DowngradeIssue(id, rationale string) (QCIssue, error)
	AppendNegotiation(id string, entry QCNegotiationEntry) error
	Snapshot() ([]byte, error)
	Restore(data []byte) error
}

// QCLedgerReproFileUpdater is an optional QCLedger capability that updates an open blocker's
// repair_hint and (when non-empty) attaches a validated repro_file path atomically. Once a
// non-empty repro_file is attached to an issue, it is locked and cannot be replaced with a
// different file.
type QCLedgerReproFileUpdater interface {
	UpdateIssueHintWithReproFile(id, repairHint, reproFile string) (QCIssue, error)
}

// QCLedgerFactory constructs the domain ledger used when RunQCPhase is called
// without an explicit QCSessionConfig.Ledger.
type QCLedgerFactory func(criteria map[string]string) (QCLedger, error)

var (
	qcLedgerFactoryMu sync.RWMutex
	qcLedgerFactory   QCLedgerFactory
)

// RegisterQCLedgerFactory installs the process-wide QC ledger constructor.
func RegisterQCLedgerFactory(factory QCLedgerFactory) {
	qcLedgerFactoryMu.Lock()
	qcLedgerFactory = factory
	qcLedgerFactoryMu.Unlock()
}

func newQCLedger(criteria map[string]string) (QCLedger, error) {
	qcLedgerFactoryMu.RLock()
	factory := qcLedgerFactory
	qcLedgerFactoryMu.RUnlock()
	if factory == nil {
		return nil, errors.New("qc ledger factory is not registered; pass QCSessionConfig.Ledger")
	}
	return factory(criteria)
}
