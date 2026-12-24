package register

import (
	"time"

	"github.com/google/uuid"
)

const (
	regLocaleTag  = "en-US"
	regLocaleList = "en-US"
)

func newRegisterUUID() string { return uuid.NewString() }

func regPacificLocation() *time.Location {
	if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		return loc
	}
	return time.FixedZone("PST", -8*3600)
}

func regTimezoneOffsetMinutes(now time.Time) int {
	_, offset := now.In(regPacificLocation()).Zone()
	return offset / 60
}

func quotedHeader(value string) string { return `"` + value + `"` }
