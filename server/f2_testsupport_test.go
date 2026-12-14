package server

import (
	"context"
	"testing"
)

// quiesceServerOnCleanup stops every goroutine Server.New started before the
// test's temp directories are removed.
//
// The race it closes: t.TempDir() registers its own RemoveAll as a cleanup, and
// the archive worker, the side-question snapshot writer and (via m.dir) the
// archive recovery stages all keep writing under those directories while the
// test body runs. On Windows RemoveAll then fails with
// "directory is not empty" — the failure was reported as a flake because it
// depends on whether a worker's 2s poll happened to land inside the removal.
//
// Two ordering facts make this the right shape, and neither is optional:
//   - t.Cleanup is LIFO, so a cleanup registered AFTER the t.TempDir() calls runs
//     BEFORE their RemoveAll. Registering earlier (e.g. via defer, which runs
//     before every cleanup) would not help.
//   - Server has no production Stop(), so cancellation alone is not a barrier:
//     archiveWG and side.done are the only handles the tests have. They are read
//     here rather than in the test bodies so a future worker that needs a new
//     barrier fails in one place instead of in each caller.
//
// Callers that drive routes synchronously through Handler() use this directly.
// The tests that genuinely need a live service context (TestTaskArchiveAPIQueue
// ListAndLimits, TestFindingTraffic*) keep building their Server by hand with a
// pre-cancelled context.
func quiesceServerOnCleanup(t *testing.T, s *Server, cancel context.CancelFunc) {
	t.Helper()
	t.Cleanup(func() {
		cancel()
		s.archiveWG.Wait()
		<-s.side.done
	})
}
