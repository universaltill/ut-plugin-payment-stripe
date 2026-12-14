package main

// Reader discovery: op "list" of the read-only hook payment.stripe.readers.
// Returns the account's Terminal readers so the till can offer them in
// Settings > Card readers (or register the only sandbox reader of a test shop).
// GET /v1/terminal/readers needs the key's "Terminal Readers: read" permission.
// Only id, label, device_type, status and location are returned: the serial
// number and IP address Stripe also sends are dropped. Never log Stripe's
// message (it echoes the key).

import (
	"encoding/json"
	"net/url"
	"regexp"
)

const (
	declineInvalidLocation = "invalid_location"
	errKeyLacksTerminal    = "key_lacks_terminal_read"
	errStripe              = "stripe_error"
	maxListedReaders       = 16
)

var locationIDRe = regexp.MustCompile(`^tml_[A-Za-z0-9]{1,64}$`)

type listedReader struct {
	ID         string `json:"reader_id"`
	Label      string `json:"label"`
	DeviceType string `json:"device_type"`
	Status     string `json:"status"` // online | offline (Stripe's words)
	Location   string `json:"location,omitempty"`
	Livemode   bool   `json:"livemode"` // lets the till check the reader against its mode (ADR-0260)
}

// listReaders returns the readers (at most 16, malformed ids skipped), or a
// reason: invalid_location, invalid_secret_key, key_lacks_terminal_read,
// network_error, stripe_error.
func listReaders(api stripeAPI, locationID string) ([]listedReader, string) {
	return listReadersMode(api, locationID, "")
}

// listReadersMode is listReaders plus the host mode guard (ADR-0260 s5): when
// hostMode is "test"/"live", a reader whose livemode differs (or is missing,
// so it cannot be proven to match) refuses the whole answer with
// reader_mode_mismatch; nothing is returned.
func listReadersMode(api stripeAPI, locationID, hostMode string) ([]listedReader, string) {
	path := "/v1/terminal/readers?limit=" + url.QueryEscape("16")
	if locationID != "" {
		if !locationIDRe.MatchString(locationID) {
			return nil, declineInvalidLocation
		}
		path += "&location=" + locationID
	}
	body, status, ok := api.call("GET", path, "", "")
	if !ok {
		return nil, "network_error"
	}
	switch {
	case status == 401:
		return nil, declineInvalidKey
	case status == 403:
		return nil, errKeyLacksTerminal
	case status != 200:
		return nil, errStripe
	}
	var resp struct {
		Data []struct {
			ID         string          `json:"id"`
			Label      string          `json:"label"`
			DeviceType string          `json:"device_type"`
			Status     string          `json:"status"`
			Location   json.RawMessage `json:"location"`
			Livemode   *bool           `json:"livemode"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return nil, errStripe
	}
	rows := []listedReader{}
	for _, r := range resp.Data {
		if len(rows) >= maxListedReaders {
			break
		}
		if !validReaderID(r.ID) {
			continue
		}
		if hostMode != "" && (r.Livemode == nil || !modeMatches(hostMode, *r.Livemode)) {
			return nil, declineReaderModeMismatch
		}
		rows = append(rows, listedReader{ID: r.ID, Label: r.Label, DeviceType: r.DeviceType, Status: r.Status, Location: locationOf(r.Location), Livemode: r.Livemode != nil && *r.Livemode})
	}
	return rows, ""
}

// locationOf reads Stripe's location: an id string, or an expanded object.
func locationOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.ID
}

func listAnswer(api stripeAPI, locationID, hostMode string) []byte {
	rows, reason := listReadersMode(api, locationID, hostMode)
	if reason != "" {
		b, _ := json.Marshal(map[string]any{"readers": []listedReader{}, "error": hostKeyReason(reason, hostMode)})
		return b
	}
	b, _ := json.Marshal(map[string]any{"readers": rows})
	return b
}
