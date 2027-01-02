package emailpool

import "time"

const (
	KindICloud      = "icloud"
	KindDomain      = "domain"
	KindGmail       = "gmail"
	KindICloudRelay = "icloud_relay"

	Available = "available"
	Reserved  = "reserved"
	Bound     = "bound"
	Invalid   = "invalid"
	Cooldown  = "cooldown"
	Disabled  = "disabled"
	Review    = "review"

	StatusUnused     = "unused"
	StatusUsed       = "used"
	CredentialPrefix = "enc:"
)

// Inventory contains counts only. Stored means local material is present,
// not that a third-party authorization is currently valid.
type Inventory struct {
	Kind   string
	Total  int64
	Used   int64
	Stored int64
}

// AliasCounts summarizes the local copy of the OmniMail iCloud aliases.
// Review is the part of Used whose registration outcome is unknown.
type AliasCounts struct {
	Available int64 `json:"available"`
	Used      int64 `json:"used"`
	Review    int64 `json:"review"`
}

type AliasSync struct {
	AliasCounts
	Added   int64 `json:"added"`
	Removed int64 `json:"removed"`
}

// Entry is one email address remembered by the registration pool. iCloud
// privacy aliases are created by OmniMail; domain mailboxes are created by
// this service and tracked locally until used.
type Entry struct {
	ID             uint64
	Kind           string
	Provider       string
	Email          string
	Domain         string
	Status         string
	UsedAt         *time.Time
	UsedFor        string
	Metadata       string
	AccountID      uint64
	Disabled       bool
	Health         string
	ReservedUntil  *time.Time
	RetryAt        *time.Time
	LastVerifiedAt *time.Time
	LastError      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// State separates ownership from credential health. Status remains the occupancy
// flag for inventory, including rows that predate explicit account bindings.
func (e Entry) State(now time.Time) string {
	if e.Status == StatusUsed {
		if e.ReservedUntil != nil && now.Before(*e.ReservedUntil) {
			return Reserved
		}
		if e.AccountID != 0 {
			return Bound
		}
		return Review
	}
	if e.Disabled {
		return Disabled
	}
	if e.Health == Invalid {
		return e.Health
	}
	if e.RetryAt != nil && now.Before(*e.RetryAt) {
		return Cooldown
	}
	return Available
}
