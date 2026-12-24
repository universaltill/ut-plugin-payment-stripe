package main

// Card lines for the customer receipt (ut-docs#8564). "Provide receipts"
// (docs.stripe.com/terminal/features/receipts, read 2026-12-24): on a printed
// receipt for an EMV card the account type (optional in the US), the
// application name and the AID are required; ARC, cryptogram, TVR and TSI are
// optional. Core prints `receipt_text` from the approve answer under the tender
// lines. The lines hold card-network terms and values only, so there is nothing
// to translate.

import "strings"

// cardSlip builds the lines, "" when the charge carries no EMV block (a swipe,
// or a read that came too early): a slip without the AID is not a card receipt.
func cardSlip(c cardPresent) string {
	aid := slipValue(c.Receipt.AID, 32)
	if aid == "" {
		return ""
	}
	first := strings.ToUpper(strings.ReplaceAll(slipValue(c.Brand, 24), "_", " "))
	if isLast4(c.Last4) {
		first = strings.TrimSpace(first + " **** " + c.Last4)
	}
	lines := []string{first, slipValue(c.Receipt.AppName, 32), "AID: " + aid}
	if t := slipValue(c.Receipt.AccountType, 24); t != "unknown" {
		lines = append(lines, strings.ToUpper(t))
	}
	if a := slipValue(c.Receipt.AuthCode, 16); a != "" {
		lines = append(lines, "AUTH: "+a)
	}
	var keep []string
	for _, l := range lines {
		if l != "" {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

// slipValue is a provider value fit for paper: printable ASCII within max, else
// left out whole (a cut or cleaned value would be a wrong one).
func slipValue(v string, max int) string {
	v = strings.TrimSpace(v)
	if cleanASCII(v, max) != v {
		return ""
	}
	return v
}

func isLast4(s string) bool { return len(s) == 4 && strings.Trim(s, "0123456789") == "" }

// storedFields is what plugin storage keeps of an approve answer: the card
// lines belong to core's payment row only.
func storedFields(f map[string]any) map[string]any {
	out := make(map[string]any, len(f))
	for k, v := range f {
		if k != "receipt_text" {
			out[k] = v
		}
	}
	return out
}
