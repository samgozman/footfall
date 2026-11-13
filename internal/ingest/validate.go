// Package ingest validates and normalizes event batches before they are stored.
package ingest

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/samgozman/footfall/internal/geo"
	"github.com/samgozman/footfall/internal/store"
)

// Limits shared with clients through the batch response.
const (
	MaxEvents       = 200
	FlushIntervalS  = 300
	maxProps        = 32
	maxStringLen    = 64
	maxListItems    = 16
	maxListItemLen  = 16
	futureTolerance = 24 * time.Hour
	pastTolerance   = 30 * 24 * time.Hour
)

// Reserved event names with server-side side effects.
const (
	SnapshotEvent = "app.snapshot"
	LocationEvent = "app.location"
)

var (
	eventName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+){1,3}$`)
	screen    = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+){0,4}$`)
	propKey   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	clientID  = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	enumValue = regexp.MustCompile(`^[A-Za-z0-9_.:+/-]*$`)
)

// Event is one event as the client sent it.
type Event struct {
	ID           string
	Name         string
	TS           time.Time
	SessionID    string
	Seq          int32
	Screen       string
	ParentScreen string
	FlowID       string
	ParentFlowID string
	Props        map[string]any
}

// Rejection explains why one event was dropped.
type Rejection struct {
	ID     string
	Reason string
}

// Prepared is the storable part of a batch.
type Prepared struct {
	Rows     []store.EventRow
	Rejected []Rejection
	Profile  map[string]any
	Location *store.Location
}

// Prepare validates every event on its own, so one bad event never costs the batch.
// allowed is nil unless the app runs in strict mode.
func Prepare(events []Event, allowed map[string]bool, now time.Time) Prepared {
	var p Prepared
	seen := make(map[string]bool, len(events))
	for _, e := range events {
		reason := check(e, allowed)
		if reason == "" && seen[e.ID] {
			reason = "duplicate_id"
		}
		if reason != "" {
			p.Rejected = append(p.Rejected, Rejection{ID: e.ID, Reason: reason})
			continue
		}
		seen[e.ID] = true
		row := store.EventRow{
			EventID: e.ID, Name: e.Name, TS: e.TS.UTC(), SessionID: e.SessionID, Seq: e.Seq,
			Screen: e.Screen, ParentScreen: e.ParentScreen, FlowID: e.FlowID, ParentFlowID: e.ParentFlowID,
			Props: e.Props,
		}
		row.TSSuspect = e.TS.After(now.Add(futureTolerance)) || e.TS.Before(now.Add(-pastTolerance))
		switch e.Name {
		case SnapshotEvent:
			p.Profile = e.Props
		case LocationEvent:
			row.Props, p.Location = normalizeLocation(e.Props)
		}
		p.Rows = append(p.Rows, row)
	}
	return p
}

func check(e Event, allowed map[string]bool) string {
	switch {
	case !clientID.MatchString(e.ID):
		return "invalid_id"
	case !eventName.MatchString(e.Name):
		return "invalid_name"
	case allowed != nil && !allowed[e.Name]:
		return "unknown_event"
	case e.TS.IsZero():
		return "invalid_ts"
	case e.Seq < 0:
		return "invalid_seq"
	case !optional(screen, e.Screen) || !optional(screen, e.ParentScreen):
		return "invalid_screen"
	case !optional(clientID, e.SessionID) || !optional(clientID, e.FlowID) || !optional(clientID, e.ParentFlowID):
		return "invalid_link_id"
	}
	return checkProps(e.Props)
}

func optional(re *regexp.Regexp, s string) bool {
	return s == "" || re.MatchString(s)
}

func checkProps(props map[string]any) string {
	if len(props) > maxProps {
		return "too_many_props"
	}
	for k, v := range props {
		if !propKey.MatchString(k) {
			return "invalid_prop_key"
		}
		if reason := checkValue(v); reason != "" {
			return reason
		}
	}
	return ""
}

func checkValue(v any) string {
	switch x := v.(type) {
	case bool:
		return ""
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "invalid_prop_value"
		}
		return ""
	case string:
		return checkString(x, maxStringLen)
	case []any:
		if len(x) > maxListItems {
			return "prop_list_too_long"
		}
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				return "invalid_prop_value"
			}
			if reason := checkString(s, maxListItemLen); reason != "" {
				return reason
			}
		}
		return ""
	default:
		return "invalid_prop_value"
	}
}

func checkString(s string, limit int) string {
	if len(s) > limit {
		return "prop_too_long"
	}
	if !enumValue.MatchString(s) {
		return "prop_not_enum"
	}
	return ""
}

// Props reduced on arrival and never stored: an IANA zone or a client's currency list can
// single out an install, so only the zone's country is kept.
var unstoredLocationProps = []string{"time_zone", "currencies"}

func normalizeLocation(props map[string]any) (map[string]any, *store.Location) {
	str := func(k string) string { s, _ := props[k].(string); return s }
	l := &store.Location{
		Storefront:     geo.NormalizeCountry(str("storefront")),
		Region:         geo.NormalizeCountry(str("region")),
		TZCountry:      geo.TimeZoneCountry(str("time_zone")),
		DeviceLanguage: str("device_language"),
		AppLanguage:    str("app_language"),
		BaseCurrency:   strings.ToUpper(str("base_currency")),
		LocaleCurrency: strings.ToUpper(str("locale_currency")),
	}
	out := make(map[string]any, len(props))
	for k, v := range props {
		if !slices.Contains(unstoredLocationProps, k) {
			out[k] = v
		}
	}
	for k, v := range map[string]string{"storefront": l.Storefront, "region": l.Region} {
		if _, ok := props[k]; ok {
			out[k] = v
		}
	}
	return out, l
}

// VersionLess compares dotted versions numerically where it can ("1.10" > "1.9").
func VersionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(pa), len(pb)) {
		x, y := part(pa, i), part(pb, i)
		nx, ex := strconv.Atoi(x)
		ny, ey := strconv.Atoi(y)
		if ex == nil && ey == nil {
			if nx != ny {
				return nx < ny
			}
			continue
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func part(parts []string, i int) string {
	if i < len(parts) {
		return parts[i]
	}
	return "0"
}

// Enabled reports whether a client at appVersion should keep sending.
func Enabled(app store.App, appVersion string) bool {
	return app.Enabled && (app.MinAppVersion == "" || !VersionLess(appVersion, app.MinAppVersion))
}

// ReasonCounts groups rejections for metrics.
func ReasonCounts(rejected []Rejection) map[string]int {
	out := map[string]int{}
	for _, r := range rejected {
		out[r.Reason]++
	}
	return out
}
