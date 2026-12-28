package account

import (
	"regexp"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
)

// LastErrorMuseSessionRejected marks accounts whose login muse.ai refused, as
// opposed to accounts awaiting a manual verification.
const LastErrorMuseSessionRejected = "Muse 会话已失效，请重新导入 Cookie"

var EmailPattern = regexp.MustCompile(`^[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)

// EmailFromName recognizes an account label that is itself an address.
func EmailFromName(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > 254 || !EmailPattern.MatchString(name) {
		return ""
	}
	return name
}

// MuseEmailName keeps the full address in Email even for addresses
// longer than the account display name column.
func MuseEmailName(email string) string {
	name := []rune(strings.TrimSpace(email))
	if len(name) > 160 {
		return string(name[:159]) + "…"
	}
	return string(name)
}

type MuseOutcome string

const (
	MuseProduct       MuseOutcome = "PRODUCT"
	MuseCheckpoint    MuseOutcome = "AGE_CHECKPOINT"
	MuseWaitlist      MuseOutcome = "WAITLIST"
	MuseBlocked       MuseOutcome = "BLOCKED"
	MuseFail          MuseOutcome = "FAIL"
	MuseOutcomeWindow             = 30
)

// Result keeps a known checkpoint subtype without guessing an unspecified one.
func (o MuseOutcome) Result(checkpoint string) string {
	switch o {
	case MuseProduct:
		return "success"
	case MuseWaitlist:
		return "waitlist"
	case MuseBlocked:
		return "blocked"
	case MuseCheckpoint:
		if checkpoint == "age" || checkpoint == "face" {
			return checkpoint
		}
		return "checkpoint"
	default:
		return "failed"
	}
}

// MuseOutcomeForResult maps the detailed registration result (not session
// completion or a later email change) to the site-wide reporting buckets.
func MuseOutcomeForResult(result string) MuseOutcome {
	switch result {
	case "success":
		return MuseProduct
	case "age", "face", "checkpoint":
		return MuseCheckpoint
	case "waitlist":
		return MuseWaitlist
	case "blocked":
		return MuseBlocked
	case "failed":
		return MuseFail
	default:
		return ""
	}
}

// No credentials, emails or user identifiers belong in site-wide statistics.
// The task key is used for deduplication only and is never returned by the API.
type MuseRegistrationSample struct {
	TaskID     string
	GroupID    string
	GroupName  string
	Outcome    MuseOutcome
	FinishedAt time.Time
}

// MuseRegistrationRecord is private to one admin. The timeline contains
// only local event codes and times, never provider messages or credentials.
type MuseRegistrationRecord struct {
	LoginOnly         bool
	ID                string
	AdminID           uint64
	Batch             bool
	GroupID           string
	Attempted         bool
	GroupName         string
	EncryptedEmail    string
	EncryptedTarget   string
	Status            string
	Result            string
	AccountID         uint64
	LastStep          string
	ErrorCode         string
	VerificationKind  string
	UpstreamStatus    int
	EncryptedUpstream string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	ExpiresAt         time.Time
	FinishedAt        *time.Time
	Timeline          string
}

// MuseRegistrationReceipt is the minimal per-task evidence needed to
// rebuild a batch. Public registration samples never include a local account ID.
type MuseRegistrationReceipt struct {
	Result    string
	LoginOnly bool
	AccountID uint64
}

type MuseRecordEvent struct {
	ExitIP    string                   `json:"exitIp,omitempty"`
	Country   string                   `json:"country,omitempty"`
	FromProxy string                   `json:"fromProxy,omitempty"`
	ToProxy   string                   `json:"toProxy,omitempty"`
	Phases    []egress.ConnectionPhase `json:"phases,omitempty"`
	Step      string                   `json:"step"`
	Reason    string                   `json:"reason,omitempty"`
	At        time.Time                `json:"at"`
}

// MuseRegistrationCommit identifies the record that must be saved with the account.
type MuseRegistrationCommit struct {
	UpstreamStatus    int
	EncryptedUpstream string
	LoginOnly         bool
	// AllowVerification permits persisting a verified existing-account login
	// whose only pending step is Muse's age confirmation. It is never used
	// for new registrations or other pending outcomes.
	AllowVerification bool
	AdminID           uint64
	TaskID            string
	GroupID           string
	GroupName         string
	Result            string
	At                time.Time
}

// MuseAccessDecision restricts a pending/denied product decision to the
// primary login identity that was actually checked. It never replaces credentials.
type MuseAccessDecision struct {
	Expected Credential
	Result   string
}

type MuseRecordUpdate struct {
	Access *MuseAccessDecision
	// Only a terminal registration owning this reservation may settle it.
	MailboxID      uint64
	ReleaseMailbox bool
	LoginOnly      bool
	GroupID        string
	GroupName      string
	Attempted      bool
	// Earlier contains only display events immediately preceding Event.
	// Only Event may change the durable task state.
	Earlier           []MuseRecordEvent
	Event             MuseRecordEvent
	Result            string
	AccountID         uint64
	EncryptedTarget   string
	ErrorCode         string
	VerificationKind  string
	UpstreamStatus    int
	EncryptedUpstream string
	ExpiresAt         time.Time
	Finish            bool
}

// MuseLoginReview binds the credential refresh to its reserved Gmail and task.
type MuseLoginReview struct {
	UpstreamStatus    int
	EncryptedUpstream string
	AdminID           uint64
	TaskID            string
	VMID              string
}

// MuseBindingCommit is the atomic account and mailbox update following a
// verified contact change. An empty credential pair preserves a legacy jar.
type MuseBindingCommit struct {
	Recovery                                           bool // Read-only proof; the same exact lease may have expired.
	SyncConfirmed                                      bool
	OldEmail, NewEmail, Owner                          string
	KeepOld                                            bool
	EncryptedState, EncryptedPrimary, EncryptedRefresh string
	ExpiresAt                                          time.Time
}

// MuseStartClaim deduplicates a request separately from its active resource.
type MuseStartClaim struct {
	AdminID                    uint64
	TaskID, Key, Scope, Intent string
	Now, HoldUntil             time.Time
}
