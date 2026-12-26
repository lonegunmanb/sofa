package actors

// Stage 16 extends the TaskWorkerCluster model with the draining shutdown
// migration path: WorkerBeginShutdown flips worker_draining and records any
// pre-execution reservation, while WorkerAcceptStartTask rejects fresh
// reservations once draining. ClusterInv_NoNewReserveWhileDraining is the
// safety invariant excluding new admissions after drain entry; a separate
// scheduled migration trace is the reachability witness that an accepted slot
// survives drain entry and settles to zero active reservations.
//
//sofa:actor name=TaskWorker type=TaskWorkerActor package=worker domain_type=WorkerStateDomain
