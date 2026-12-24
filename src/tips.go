package main

// On-reader tips (ut-docs#8562). Documented (read 2026-12-24):
//   - docs.stripe.com/terminal/features/collecting-tips/on-reader: a Terminal
//     Configuration carries three percentages, or three fixed amounts, or both
//     with smart_tip_threshold (amounts below it, percentages from it on). With
//     more than one currency every currency needs the same keys. Readers take
//     up to 5 minutes to pick a change up. amount_eligible sets what the
//     percentages are worked out on; 0 skips tipping; above 0 together with
//     skip_tipping is an error; equal to the amount it is ignored.
//   - docs.stripe.com/terminal/fleet/configurations-overview: a configuration is
//     assigned to a location with configuration_overrides; a location without
//     its own tipping inherits the account default
//     (GET /v1/terminal/configurations?is_account_default=true).
//
// A configuration belongs to the LOCATION: setting tips changes every reader
// there. The account default is read but never changed.

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const tipModeOff = "off"

// tipBasis is the per-payment tip part of process_config. skip: no tip screen.
// base > 0: suggest tips on that part only. A basis that cannot be right (below
// zero or above the amount) shows no tip screen rather than a wrong suggestion.
func (c *terminalCharger) tipBasis() (skip bool, base int64) {
	if c.tipOff || c.hold || c.tillTip {
		return true, 0
	}
	switch e := c.tipEligible; {
	case e == nil || *e == c.amount:
		return false, 0
	case *e <= 0 || *e > c.amount:
		return true, 0
	default:
		return false, *e
	}
}

// tipSet is the tipping of one currency in a Configuration.
type tipSet struct {
	Percentages []int   `json:"percentages"`
	Amounts     []int64 `json:"fixed_amounts"`
	SwitchAt    int64   `json:"smart_tip_threshold"`
}

func (s tipSet) empty() bool { return len(s.Percentages) == 0 && len(s.Amounts) == 0 }

func (s tipSet) equal(o tipSet) bool {
	return slices.Equal(s.Percentages, o.Percentages) && slices.Equal(s.Amounts, o.Amounts) && s.SwitchAt == o.SwitchAt
}

// sameKeys: Stripe wants the same configuration keys for every currency.
func (s tipSet) sameKeys(o tipSet) bool {
	return (len(s.Percentages) > 0) == (len(o.Percentages) > 0) && (len(s.Amounts) > 0) == (len(o.Amounts) > 0) && (s.SwitchAt > 0) == (o.SwitchAt > 0)
}

// valid: three percentages, or three amounts, or both with a threshold.
func (s tipSet) valid() bool {
	pct, amt := len(s.Percentages) > 0, len(s.Amounts) > 0
	switch {
	case !pct && !amt, pct && !validTipPercents(s.Percentages), amt && !validTipAmounts(s.Amounts):
		return false
	case pct && amt:
		return s.SwitchAt > 0 && s.SwitchAt <= maxCartMinor
	}
	return s.SwitchAt == 0
}

func (s tipSet) form(cur string) string {
	var parts []string
	for _, n := range s.Percentages {
		parts = append(parts, fmt.Sprintf("tipping[%s][percentages][]=%d", cur, n))
	}
	for _, n := range s.Amounts {
		parts = append(parts, fmt.Sprintf("tipping[%s][fixed_amounts][]=%d", cur, n))
	}
	if s.SwitchAt > 0 {
		parts = append(parts, fmt.Sprintf("tipping[%s][smart_tip_threshold]=%d", cur, s.SwitchAt))
	}
	return strings.Join(parts, "&")
}

// parseTipPercents reads "10,15,20" (comma separated whole numbers); anything
// that is not a list of integers yields nil.
func parseTipPercents(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// threeDistinct: the reader shows three suggestions.
func threeDistinct[T int | int64](v []T, max T) bool {
	if len(v) != 3 || v[0] == v[1] || v[1] == v[2] || v[0] == v[2] {
		return false
	}
	return slices.Min(v) >= 1 && slices.Max(v) <= max
}

func validTipPercents(p []int) bool  { return threeDistinct(p, 100) }
func validTipAmounts(a []int64) bool { return threeDistinct(a, maxCartMinor) }

// tipsByCurrency reads the tipping block of a Configuration object. Its values
// are per-currency objects; anything else in there is not a currency.
func tipsByCurrency(body []byte) (map[string]tipSet, bool) {
	var c struct {
		Tipping map[string]json.RawMessage `json:"tipping"`
	}
	if json.Unmarshal(body, &c) != nil {
		return nil, false
	}
	out := map[string]tipSet{}
	for cur, raw := range c.Tipping {
		var s tipSet
		if currencyCodeRe.MatchString(cur) && json.Unmarshal(raw, &s) == nil && !s.empty() {
			out[cur] = s
		}
	}
	return out, true
}

func getConfig(api stripeAPI, cfg string) (map[string]tipSet, string) {
	body, status, ok := api.call("GET", "/v1/terminal/configurations/"+cfg, "", "")
	if !ok {
		return nil, "network_error"
	}
	if status != 200 {
		return nil, apiReason(status, body)
	}
	tips, ok := tipsByCurrency(body)
	if !ok {
		return nil, errStripe
	}
	return tips, ""
}

// accountTips reads the account default configuration's tips.
func accountTips(api stripeAPI) (map[string]tipSet, string) {
	body, status, ok := api.call("GET", "/v1/terminal/configurations?is_account_default=true&limit=1", "", "")
	if !ok {
		return nil, "network_error"
	}
	if status != 200 {
		return nil, apiReason(status, body)
	}
	var l struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &l) != nil {
		return nil, errStripe
	}
	if len(l.Data) == 0 {
		return nil, ""
	}
	tips, ok := tipsByCurrency(l.Data[0])
	if !ok {
		return nil, errStripe
	}
	return tips, ""
}

// locationConfig returns the reader's location id and the configuration
// assigned to it ("" = none), via GET reader and GET location.
func locationConfig(api stripeAPI, p eventPayload) (loc, cfg, reason string) {
	rd, reason := readerView(api, p.ReaderID, p.HostMode)
	if reason != "" {
		return "", "", reason
	}
	loc = rd.location
	if !locationIDRe.MatchString(loc) {
		return "", "", "no_location"
	}
	body, status, ok := api.call("GET", "/v1/terminal/locations/"+loc, "", "")
	if !ok {
		return "", "", "network_error"
	}
	if status != 200 {
		return "", "", apiReason(status, body)
	}
	var l struct {
		Override json.RawMessage `json:"configuration_overrides"`
	}
	if json.Unmarshal(body, &l) != nil {
		return "", "", errStripe
	}
	cfg = locationOf(l.Override) // an id string, or an expanded object
	if cfg != "" && !configIDRe.MatchString(cfg) {
		return "", "", errStripe
	}
	return loc, cfg, ""
}

// tippingAnswer: op "status" reads the tips the reader shows in one currency
// (read-only); op "apply" sets them for the reader's location. Tips named in
// the payload win as a whole; without any, the saved percentages are used.
func tippingAnswer(api stripeAPI, p eventPayload, saved []int, currency string) []byte {
	cur := strings.ToLower(strings.TrimSpace(currency))
	if !validReaderID(p.ReaderID) {
		return hookFail(declineInvalidReader, nil)
	}
	if !currencyCodeRe.MatchString(cur) {
		return hookFail("currency_required", nil)
	}
	switch p.Op {
	case "status":
		return tipStatus(api, p, cur)
	case "apply":
		want := tipSet{Percentages: p.TipPercents, Amounts: p.TipAmounts, SwitchAt: p.TipSwitchAt}
		if want.empty() && want.SwitchAt == 0 {
			want.Percentages = saved
		}
		if !want.valid() {
			return hookFail("invalid_tips", nil)
		}
		return tipApply(api, p, cur, want)
	}
	return hookFail("invalid_op", nil)
}

func tipStatus(api stripeAPI, p eventPayload, cur string) []byte {
	_, cfg, reason := locationConfig(api, p)
	if reason != "" {
		return hookFail(reason, nil)
	}
	scope, tips := "location", map[string]tipSet{}
	if cfg != "" {
		if tips, reason = getConfig(api, cfg); reason != "" {
			return hookFail(reason, nil)
		}
	}
	if len(tips) == 0 { // the location inherits tipping as a whole
		if tips, reason = accountTips(api); reason != "" {
			return hookFail(reason, nil)
		}
		scope = "account"
	}
	s, ok := tips[cur]
	if !ok {
		return hookOK(map[string]any{"configured": false})
	}
	out := map[string]any{"configured": true, "scope": scope}
	if len(s.Percentages) > 0 {
		out["percentages"] = s.Percentages
	}
	if len(s.Amounts) > 0 {
		out["amounts"] = s.Amounts
	}
	if s.SwitchAt > 0 {
		out["threshold"] = s.SwitchAt
	}
	return hookOK(out)
}

// tipApply UPDATES the configuration already assigned to the location, so a
// splash screen or other setting there is untouched; only when there is none it
// creates one and assigns it. Other currencies on it are sent along unchanged
// (whether an update merges or replaces them is not documented) and Stripe's
// answer must show the tips asked for.
func tipApply(api stripeAPI, p eventPayload, cur string, want tipSet) []byte {
	loc, cfg, reason := locationConfig(api, p)
	if reason != "" {
		return hookFail(reason, nil)
	}
	form, path, key := want.form(cur), "/v1/terminal/configurations", ""
	if cfg != "" {
		have, reason := getConfig(api, cfg)
		if reason != "" {
			return hookFail(reason, nil)
		}
		var others []string
		for c := range have {
			if c != cur {
				others = append(others, c)
			}
		}
		slices.Sort(others)
		for _, c := range others {
			if !have[c].sameKeys(want) {
				return hookFail("tipping_currency_conflict", nil)
			}
			form += "&" + have[c].form(c)
		}
		path += "/" + cfg
	} else {
		h := fnv.New64a()
		_, _ = h.Write([]byte(form))
		key = idemKey("ut-tipcfg", loc, fmt.Sprintf("%x", h.Sum64()), p.EventID)
	}
	body, status, ok := api.call("POST", path, form, key)
	if !ok {
		return hookFail("network_error", nil)
	}
	if status != 200 {
		return hookFail(apiReason(status, body), nil)
	}
	if got, ok := tipsByCurrency(body); !ok || !got[cur].equal(want) {
		return hookFail("tipping_not_applied", nil)
	}
	if cfg != "" {
		return hookOK(map[string]any{"created": false, "scope": "location"})
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &created)
	if !configIDRe.MatchString(created.ID) {
		return hookFail(errStripe, nil)
	}
	body, status, ok = api.call("POST", "/v1/terminal/locations/"+loc, "configuration_overrides="+url.QueryEscape(created.ID), "")
	if !ok {
		return hookFail("network_error", nil)
	}
	if status != 200 {
		return hookFail(apiReason(status, body), nil)
	}
	return hookOK(map[string]any{"created": true, "scope": "location"})
}
