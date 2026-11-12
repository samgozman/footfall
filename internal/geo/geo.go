// Package geo holds the embedded country tables: time zone to country,
// ISO 3166 alpha-3 to alpha-2, country to currency and country to macro-region.
package geo

import (
	"bufio"
	"bytes"
	_ "embed"
	"strings"
)

// Macro-regions used when a country is too rare to report on its own.
const (
	AreaOther   = "other"
	AreaUnknown = "unknown"
)

// Country is one row of the embedded country table.
type Country struct {
	Alpha2   string
	Alpha3   string
	Currency string
	Area     string
}

var (
	//go:embed data/countries.tsv
	countriesTSV []byte
	//go:embed data/zone.tab
	zoneTab []byte
	//go:embed data/links.tab
	linksTab []byte

	byAlpha2 = map[string]Country{}
	byAlpha3 = map[string]Country{}
	tzToCC   = map[string]string{}
	tzLinks  = map[string]string{}
	all      []Country
)

func init() {
	eachRow(countriesTSV, func(f []string) {
		c := Country{Alpha2: f[0], Alpha3: f[1], Currency: f[2], Area: f[3]}
		if c.Currency == "-" {
			c.Currency = ""
		}
		byAlpha2[c.Alpha2] = c
		byAlpha3[c.Alpha3] = c
		all = append(all, c)
	})
	eachRow(zoneTab, func(f []string) { tzToCC[f[2]] = f[0] })
	eachRow(linksTab, func(f []string) { tzLinks[f[0]] = f[1] })
}

func eachRow(data []byte, fn func([]string)) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fn(strings.Split(line, "\t"))
	}
}

// Countries returns every known country.
func Countries() []Country {
	return all
}

// NormalizeCountry returns the alpha-2 code for an alpha-2 or alpha-3 code,
// or "" when the code is unknown.
func NormalizeCountry(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	switch len(code) {
	case 2:
		if _, ok := byAlpha2[code]; ok {
			return code
		}
	case 3:
		if c, ok := byAlpha3[code]; ok {
			return c.Alpha2
		}
	}
	return ""
}

// TimeZoneCountry returns the alpha-2 country of an IANA time zone, or "".
func TimeZoneCountry(tz string) string {
	for range 4 {
		if cc, ok := tzToCC[tz]; ok {
			return cc
		}
		target, ok := tzLinks[tz]
		if !ok {
			return ""
		}
		tz = target
	}
	return ""
}

// Currency returns the ISO 4217 currency of an alpha-2 country, or "".
func Currency(alpha2 string) string {
	return byAlpha2[alpha2].Currency
}

// Area returns the macro-region of an alpha-2 country, or AreaOther.
func Area(alpha2 string) string {
	if c, ok := byAlpha2[alpha2]; ok {
		return c.Area
	}
	return AreaOther
}

// Generalize keeps a country when at least minInstalls installs share it,
// otherwise reports its macro-region.
func Generalize(alpha2 string, installs map[string]int, minInstalls int) string {
	if alpha2 == "" {
		return AreaUnknown
	}
	if installs[alpha2] >= minInstalls {
		return alpha2
	}
	return Area(alpha2)
}
