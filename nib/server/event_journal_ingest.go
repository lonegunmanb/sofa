package server

import gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"

// TaskJournalNotifier returns the task event ingestion callback.
// The implementation is deferred to the next Slice 293c worker.
func (s *Server) TaskJournalNotifier() gentask.JournalNotifier {
	return nil
}
