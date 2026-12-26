package main

// One read of a PaymentIntent with its latest charge, shared by the hold and
// receipt code. Field names: docs.stripe.com/api/payment_intents/object and
// docs.stripe.com/api/charges/object (payment_method_details.card_present),
// read 2026-12-24. Stripe's error message is never read (it echoes the key).

import (
	"encoding/json"
	"strings"
)

type cardReceipt struct {
	AccountType string `json:"account_type"`
	AppName     string `json:"application_preferred_name"`
	AID         string `json:"dedicated_file_name"`
	AuthCode    string `json:"authorization_code"`
	ARC         string `json:"authorization_response_code"`
	Cryptogram  string `json:"application_cryptogram"`
	CVM         string `json:"cardholder_verification_method"`
	TVR         string `json:"terminal_verification_results"`
	TSI         string `json:"transaction_status_information"`
}

type cardPresent struct {
	Brand         string      `json:"brand"`
	Last4         string      `json:"last4"`
	ReadMethod    string      `json:"read_method"`
	CaptureBefore int64       `json:"capture_before"` // unix; 0 = Stripe did not say
	Incremental   bool        `json:"incremental_authorization_supported"`
	Receipt       cardReceipt `json:"receipt"`
}

type piInfo struct {
	Status     string
	Currency   string
	Amount     int64
	Capturable int64
	Received   int64
	Livemode   *bool
	ChargedAt  int64 // the charge's created time, 0 without a charge
	Card       cardPresent
	Tip        int64  // taken on the reader
	RequestID  string // metadata ut_request_id: the till's authorize request
	Hold       bool   // metadata ut_hold: made to be held
	Declined   bool   // the last card was declined and Stripe waits for another
}

func parsePI(body []byte) (piInfo, bool) {
	var p struct {
		Status     string          `json:"status"`
		Currency   string          `json:"currency"`
		Amount     int64           `json:"amount"`
		Capturable int64           `json:"amount_capturable"`
		Received   int64           `json:"amount_received"`
		Livemode   *bool           `json:"livemode"`
		Charge     json.RawMessage `json:"latest_charge"`
		Details    struct {
			Tip struct {
				Amount int64 `json:"amount"`
			} `json:"tip"`
		} `json:"amount_details"`
		Metadata map[string]string `json:"metadata"`
		Last     *struct{}         `json:"last_payment_error"`
	}
	if json.Unmarshal(body, &p) != nil || p.Status == "" {
		return piInfo{}, false
	}
	info := piInfo{Status: cleanASCII(p.Status, 40), Currency: strings.ToLower(p.Currency), Amount: p.Amount,
		Capturable: p.Capturable, Received: p.Received, Livemode: p.Livemode,
		Tip: p.Details.Tip.Amount, RequestID: p.Metadata["ut_request_id"], Hold: p.Metadata["ut_hold"] == "1",
		Declined: p.Status == "requires_payment_method" && p.Last != nil}
	var ch struct {
		Created int64 `json:"created"`
		Details struct {
			Card cardPresent `json:"card_present"`
		} `json:"payment_method_details"`
	}
	// An id string (not expanded) or null leaves the charge fields empty.
	if json.Unmarshal(p.Charge, &ch) == nil {
		info.ChargedAt, info.Card = ch.Created, ch.Details.Card
	}
	return info, true
}

// readPI reads a PaymentIntent and its charge; reason is "" on success. ref
// must already be format-checked.
func readPI(api stripeAPI, ref string) (piInfo, string) {
	body, status, ok := api.call("GET", "/v1/payment_intents/"+ref+"?expand[]=latest_charge", "", "")
	if !ok {
		return piInfo{}, "network_error"
	}
	if status != 200 {
		return piInfo{}, apiReason(status, body)
	}
	info, ok := parsePI(body)
	if !ok {
		return piInfo{}, errStripe
	}
	return info, ""
}
