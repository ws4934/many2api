package emailpool

import "time"

const (
	KindICloud = "icloud"
	KindDomain = "domain"

	StatusUnused = "unused"
	StatusUsed   = "used"
)

// Entry is one email address remembered by the registration pool. iCloud
// privacy aliases are created by OmniMail; domain mailboxes are created by
// this service and tracked locally until used.
type Entry struct {
	ID        uint64
	Kind      string
	Provider  string
	Email     string
	Domain    string
	Status    string
	UsedAt    *time.Time
	UsedFor   string
	Metadata  string
	CreatedAt time.Time
	UpdatedAt time.Time
}
