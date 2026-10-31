package geo_test

import (
	"testing"

	"github.com/samgozman/footfall/internal/geo"
)

func TestNormalizeCountry(t *testing.T) {
	cases := map[string]string{"USA": "US", "isr": "IL", "DE": "DE", "de": "DE", "XXX": "", "": "", "Q": ""}
	for in, want := range cases {
		if got := geo.NormalizeCountry(in); got != want {
			t.Errorf("NormalizeCountry(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTimeZoneCountry(t *testing.T) {
	cases := map[string]string{
		"Europe/Berlin":    "DE",
		"Asia/Jerusalem":   "IL",
		"America/New_York": "US",
		"Europe/Kiev":      "UA",
		"Asia/Calcutta":    "IN",
		"US/Eastern":       "US",
		"UTC":              "",
		"Mars/Olympus":     "",
	}
	for in, want := range cases {
		if got := geo.TimeZoneCountry(in); got != want {
			t.Errorf("TimeZoneCountry(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCurrencyAndArea(t *testing.T) {
	if got := geo.Currency("BG"); got != "EUR" {
		t.Errorf("Currency(BG) = %q", got)
	}
	if got := geo.Currency("IL"); got != "ILS" {
		t.Errorf("Currency(IL) = %q", got)
	}
	areas := map[string]string{
		"DE": "eu", "GB": "europe_other", "US": "north_america", "MX": "latin_america",
		"IL": "middle_east", "JP": "asia_pacific", "NG": "africa", "ZZ": geo.AreaOther,
	}
	for cc, want := range areas {
		if got := geo.Area(cc); got != want {
			t.Errorf("Area(%q) = %q, want %q", cc, got, want)
		}
	}
	if n := len(geo.Countries()); n < 240 {
		t.Errorf("only %d countries loaded", n)
	}
}

func TestGeneralize(t *testing.T) {
	counts := map[string]int{"DE": 25, "IS": 2}
	if got := geo.Generalize("DE", counts, 20); got != "DE" {
		t.Errorf("common country generalized to %q", got)
	}
	if got := geo.Generalize("IS", counts, 20); got != "europe_other" {
		t.Errorf("rare country generalized to %q", got)
	}
	if got := geo.Generalize("", counts, 20); got != geo.AreaUnknown {
		t.Errorf("empty country generalized to %q", got)
	}
}
