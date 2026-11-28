// Package model contains the shared domain entities of the platform. It has no
// dependencies on transport, storage driver or framework packages.
package model

import "time"

// Account kinds. An installation has exactly one installation admin account.
const (
	KindInstallationAdmin = "installation_admin"
	KindOwner             = "owner"
)

// Site statuses. A site becomes published when an active deployment exists.
const (
	SiteStatusUnpublished = "unpublished"
	SiteStatusPublished   = "published"
)

// Deployment states (FR-025). pending_upload -> uploaded -> validating -> ready
// -> publishing -> active -> superseded; failed and expired are terminal.
const (
	DeploymentStatePendingUpload = "pending_upload"
	DeploymentStateUploaded      = "uploaded"
	DeploymentStateValidating    = "validating"
	DeploymentStateReady         = "ready"
	DeploymentStatePublishing    = "publishing"
	DeploymentStateActive        = "active"
	DeploymentStateSuperseded    = "superseded"
	DeploymentStateFailed        = "failed"
	DeploymentStateExpired       = "expired"
)

// Principal kinds.
const (
	PrincipalKindAccount = "account"
	PrincipalKindService = "service"
)

// Job states. "failed" is terminal after max_attempts.
const (
	JobStatePending   = "pending"
	JobStateRunning   = "running"
	JobStateCompleted = "completed"
	JobStateFailed    = "failed"
)

// Audit results.
const (
	AuditResultSuccess = "success"
	AuditResultDenied  = "denied"
	AuditResultError   = "error"
)

// Account is a tenant: an installation admin account or a site owner account.
type Account struct {
	ID        string
	Name      string
	Kind      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Principal is an identity credentials are issued to. In stage 001 a principal
// belongs to exactly one account (ADR-0003).
type Principal struct {
	ID        string
	AccountID string
	Kind      string
	Name      string
	CreatedAt time.Time
}

// Token is a stored credential. Only the SHA-256 hash is persisted.
type Token struct {
	ID          string
	PrincipalID string
	SiteID      string
	Prefix      string
	Scopes      []string
	CreatedAt   time.Time
	ExpiresAt   *time.Time
	RevokedAt   *time.Time
}

// Site is an entry in the platform site registry.
type Site struct {
	ID                   string
	AccountID            string
	Slug                 string
	Name                 string
	Status               string
	ActiveDeploymentID   string
	PreviousDeploymentID string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// PublicationStatus reports whether the site has a release to serve.
func (s Site) PublicationStatus() string {
	if s.ActiveDeploymentID != "" {
		return SiteStatusPublished
	}
	return SiteStatusUnpublished
}

// AuditEvent is a management operation record without payload/PII (FR-009).
type AuditEvent struct {
	OccurredAt       time.Time
	ActorPrincipalID string
	ActorAccountID   string
	SiteID           string
	Action           string
	Result           string
	RequestID        string
	Note             string
}

// BackupRecord is one stored snapshot (stage 006B).
type BackupRecord struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	State         string     `json:"state"`
	FileName      string     `json:"file_name"`
	SizeBytes     int64      `json:"size_bytes"`
	SHA256        string     `json:"sha256"`
	Encrypted     bool       `json:"encrypted"`
	ExternalState string     `json:"external_state"`
	SiteID        string     `json:"site_id,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	VerifiedAt    *time.Time `json:"verified_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
}

// IdempotencyRecord stores the result reference of an idempotent operation.
type IdempotencyRecord struct {
	PrincipalID string
	Operation   string
	Key         string
	RequestHash string
	StatusCode  int
	ResourceID  string
	CreatedAt   time.Time
}

// Job is a durable platform job.
type Job struct {
	ID          string
	Type        string
	Payload     []byte
	State       string
	LeaseOwner  string
	LeaseUntil  *time.Time
	Attempt     int
	MaxAttempts int
	NextRunAt   time.Time
	DedupKey    string
	LastError   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	FinishedAt  *time.Time
}

// ValidationIssue is one machine-readable bundle validation result.
type ValidationIssue struct {
	Code     string `json:"code"`
	Path     string `json:"path,omitempty"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
}

// ValidationReport is the machine-readable result of bundle validation.
type ValidationReport struct {
	Valid    bool              `json:"valid"`
	Errors   []ValidationIssue `json:"errors"`
	Warnings []ValidationIssue `json:"warnings"`
}

// FileEntry is one public file recorded in a release checksum manifest.
type FileEntry struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	MIME   string `json:"mime"`
}

// ReleaseMetadata is the immutable release record written on validation.
type ReleaseMetadata struct {
	ManifestName  string
	BundlePath    string
	PublicPath    string
	FilesChecksum string
	FileCount     int
	TotalBytes    int64
	Report        string
	ManifestJSON  string
	Now           time.Time
}

// DeploymentFileIndex maps normalized public paths to their checksums.
type DeploymentFileIndex map[string]FileEntry

// Deployment is one immutable release attempt of a site.
type Deployment struct {
	ID                 string
	SiteID             string
	State              string
	RequestedSizeBytes int64
	RequestedSHA256    string
	UploadedSizeBytes  int64
	UploadedSHA256     string
	ManifestName       string
	BundlePath         string
	PublicPath         string
	FilesChecksum      string
	FileCount          int
	TotalBytes         int64
	ErrorCode          string
	ErrorMessage       string
	ValidationReport   string
	ManifestJSON       string
	CreatedBy          string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	ValidatedAt        *time.Time
	PublishedAt        *time.Time
	ExpiresAt          *time.Time
	UploadTokenHash    []byte
	UploadTokenPrefix  string
	UploadExpiresAt    *time.Time
	UploadMaxBytes     int64
	RollbackOf         string
	LastStep           string
}
