package node

import "time"

const (
	releaseClaimAttempts      = 3
	claimReleaseRetryInterval = 2 * time.Second

	errCodeStaleEpoch              = "STALE_EPOCH"
	errCodeInvalidBaseSHA          = "INVALID_BASE_SHA"
	errCodeProtectedSourceBranch   = "PROTECTED_SOURCE_BRANCH"
	errCodeBranchOwnershipConflict = "BRANCH_OWNERSHIP_CONFLICT"
	errCodeBlobDigestMismatch      = "BLOB_DIGEST_MISMATCH"
	errCodeBlobInvalidKey          = "BLOB_INVALID_KEY"
	errCodePresignUnavailable      = "PRESIGN_UNAVAILABLE"
	errCodeInvalidInput            = "INVALID_INPUT"
	errCodeInvalidState            = "INVALID_STATE"
	errCodeNotFound                = "NOT_FOUND"
	errCodeConflict                = "CONFLICT"
)
