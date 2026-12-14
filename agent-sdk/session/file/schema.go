package file

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
)

const (
	documentKind                      = "caelis.sdk.session"
	documentVersion                   = 2
	indexVersion                      = 5
	indexFilename                     = ".sessions.index.sqlite"
	lockFilename                      = ".sessions.lock"
	transactionRecoveryMarkerFilename = ".sessions.transactions.pending"
	workspaceKeyRepairMarkerFilename  = ".sessions.workspace-key-repair-v1.json"
)

var storeRootLocks sync.Map

type storeRootLock struct {
	mu                  contextMutex
	recoveryInitialized atomic.Bool
	points              sessionLocks
	marker              contextMutex
	claims              markerClaims
	runningPoints       atomic.Int64
	bypasses            atomic.Uint64
	completed           atomic.Uint64
	indexWriter         contextMutex
}

// Config configures a file-backed Session store rooted at RootDir.
type Config struct {
	// Attachments stores native images as Session-scoped references.
	Attachments        bool
	RootDir            string
	SessionIDGenerator func() string
	EventIDGenerator   func() string
	Clock              func() time.Time
	// Diagnostics receives bounded runtime/environment diagnostics. The file
	// store never includes paths, Session identities, events, or business data.
	Diagnostics *slog.Logger
}

// Store is the file-backed implementation of session.Service.
type Store struct {
	attachments           bool
	cacheMu               sync.Mutex
	rootDir               string
	sessionIDGenerator    func() string
	eventIDGenerator      func() string
	now                   func() time.Time
	diagnostics           *slog.Logger
	pathCache             map[string]string
	eventMetadataIndexes  map[string]*eventMetadataIndex
	eventMetadataLineRead func(path string, lineNo int, offset int64)
	eventPageIndexes      map[string]*eventPageIndex
	eventPageIndexClock   uint64
	eventLogCaches        map[string]*eventLogCache
	eventLogCacheBytes    int64
	eventLogCacheClock    uint64
	// Serialize oversized history scans independently of the Store lock.
	eventHistoryReadMu sessionLocks
	// eventLogCacheMaxBytes is an internal test seam for exercising the
	// oversized-log path without allocating a production-sized fixture.
	eventLogCacheMaxBytes   int64
	eventAppendIndexMu      sessionLocks
	eventAppendIndexes      map[string]*eventAppendIndex
	eventAppendIndexBytes   int64
	eventAppendIndexClock   uint64
	durability              durabilityOps
	writeDocumentFault      func() error
	transactionFault        func(string) error
	transactionRecoveryScan func()
	// approvalRecoverySessionDone is an optional test seam invoked after one
	// Session recovery transaction has released all Store and root locks.
	approvalRecoverySessionDone func(session.SessionRef)
	// eventPageLineRead is an optional test seam for proving bounded physical
	// paging without exposing checkpoint internals through the SDK contract.
	eventPageLineRead func(path string, lineNo int, offset int64)
	// eventLogLineRead is an optional test seam for measuring incremental
	// cached history reads used by append preparation.
	eventLogLineRead func(path string, lineNo int, offset int64)
}

// TaskStore persists Task records in the SQLite database shared with the Session index.
type TaskStore struct {
	store *Store
}

type persistedDocument struct {
	Idle             session.IdleCompactionState `json:"idle_compaction,omitzero"`
	Kind             string                      `json:"kind"`
	Version          int                         `json:"version"`
	Session          session.Session             `json:"session"`
	State            map[string]any              `json:"state"`
	PendingApprovals map[string]*session.Event   `json:"pending_approvals"`
	// Version 2 readers use the presence map to suppress reapplying a
	// transaction, including state-only retries. Keep it until v2 retires.
	AppliedTransactions       map[string]bool        `json:"applied_transactions,omitempty"`
	AppliedTransactionDigests map[string]string      `json:"applied_transaction_digests,omitempty"`
	Fence                     *persistedSessionFence `json:"lease,omitempty"`
	FenceEpoch                uint64                 `json:"lease_epoch,omitempty"`
}

// persistedSessionFence retains the current version-2 document encoding while
// the unpublished SDK surface uses fence terminology. Changing this storage
// shape requires an explicit document-version migration, not an SDK alias.
type persistedSessionFence struct {
	SessionRef  session.SessionRef `json:"session_ref"`
	FenceID     string             `json:"lease_id,omitempty"`
	OwnerID     string             `json:"owner_id,omitempty"`
	ClaimDigest string             `json:"claim_digest,omitempty"`
	// Revision is retained only in the version-2 storage encoding. Session
	// fences have no renewable public revision; new documents write 1 so the
	// existing on-disk shape remains stable and older values stay readable.
	Revision     uint64    `json:"revision,omitempty"`
	FencingToken uint64    `json:"fencing_token,omitempty"`
	AcquiredAt   time.Time `json:"acquired_at,omitempty"`
}

func persistedFenceFromSession(fence session.SessionFence) *persistedSessionFence {
	return &persistedSessionFence{
		SessionRef: fence.SessionRef, FenceID: fence.FenceID, OwnerID: fence.OwnerID,
		ClaimDigest: session.SessionFenceClaimDigest(fence), Revision: 1,
		FencingToken: fence.FencingToken, AcquiredAt: fence.AcquiredAt,
	}
}

func sessionFenceFromPersisted(fence *persistedSessionFence) session.SessionFence {
	if fence == nil {
		return session.SessionFence{}
	}
	return session.RestoreSessionFenceClaimDigest(session.SessionFence{
		SessionRef: fence.SessionRef, FenceID: fence.FenceID, OwnerID: fence.OwnerID,
		FencingToken: fence.FencingToken, AcquiredAt: fence.AcquiredAt,
	}, fence.ClaimDigest)
}
