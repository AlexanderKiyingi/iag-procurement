package repo

import "time"

// BusinessLocation is the platform's business timezone, Africa/Kampala (EAT,
// UTC+3, no DST). The fixed zone is the fallback for images built without
// zoneinfo.
func BusinessLocation() *time.Location {
	if loc, err := time.LoadLocation("Africa/Kampala"); err == nil {
		return loc
	}
	return time.FixedZone("EAT", 3*60*60)
}
