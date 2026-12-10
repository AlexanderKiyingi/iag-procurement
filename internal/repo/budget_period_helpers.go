package repo

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	rePeriodYYYYMM = regexp.MustCompile(`^(\d{4})-(\d{2})$`)
	rePeriodFY     = regexp.MustCompile(`(?i)^FY\s*(\d{4})$`)
)

// DerivePeriodEnd returns the last day of a budget period label.
// Conventions:
//   - YYYY-MM → last calendar day of that month (UTC)
//   - FY####  → 31 Dec of that year (UTC)
//
// Unknown labels return (zero, false).
func DerivePeriodEnd(period string) (time.Time, bool) {
	period = strings.TrimSpace(period)
	if m := rePeriodYYYYMM.FindStringSubmatch(period); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if mo < 1 || mo > 12 || y < 1 {
			return time.Time{}, false
		}
		// Day 0 of next month = last day of this month.
		t := time.Date(y, time.Month(mo)+1, 0, 0, 0, 0, 0, time.UTC)
		return t, true
	}
	if m := rePeriodFY.FindStringSubmatch(period); m != nil {
		y, _ := strconv.Atoi(m[1])
		if y < 1 {
			return time.Time{}, false
		}
		return time.Date(y, time.December, 31, 0, 0, 0, 0, time.UTC), true
	}
	return time.Time{}, false
}

// NextPeriodLabel advances a period label by one unit.
// YYYY-MM → next month; FY#### → FY####+1. Unknown → ("", false).
func NextPeriodLabel(period string) (string, bool) {
	period = strings.TrimSpace(period)
	if m := rePeriodYYYYMM.FindStringSubmatch(period); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if mo < 1 || mo > 12 || y < 1 {
			return "", false
		}
		mo++
		if mo > 12 {
			mo = 1
			y++
		}
		return fmt.Sprintf("%04d-%02d", y, mo), true
	}
	if m := rePeriodFY.FindStringSubmatch(period); m != nil {
		y, _ := strconv.Atoi(m[1])
		if y < 1 {
			return "", false
		}
		return fmt.Sprintf("FY%d", y+1), true
	}
	return "", false
}

// RewriteFINPeriodCode replaces the period segment in a FIN:… code.
// Shape: FIN:{entity}:{period}:{account}:{cc} — period may itself contain
// colons only if malformed; we replace the known oldPeriod occurrence after
// the entity segment.
func RewriteFINPeriodCode(code, oldPeriod, newPeriod string) string {
	code = strings.TrimSpace(code)
	if !strings.HasPrefix(code, "FIN:") {
		return code
	}
	oldPeriod = strings.TrimSpace(oldPeriod)
	newPeriod = strings.TrimSpace(newPeriod)
	if oldPeriod == "" || newPeriod == "" || oldPeriod == newPeriod {
		return code
	}
	// FIN:entity:period:account:cc — split carefully; entity is UUID (no colon).
	rest := strings.TrimPrefix(code, "FIN:")
	parts := strings.SplitN(rest, ":", 4)
	if len(parts) < 3 {
		return code
	}
	// parts[0]=entity, parts[1]=period (YYYY-MM or FY…), parts[2]=account, parts[3]=cc…
	if parts[1] != oldPeriod {
		// Fallback: replace first exact :oldPeriod: occurrence.
		needle := ":" + oldPeriod + ":"
		if i := strings.Index(code, needle); i >= 0 {
			return code[:i+1] + newPeriod + code[i+len(needle)-1:]
		}
		return code
	}
	parts[1] = newPeriod
	return "FIN:" + strings.Join(parts, ":")
}
