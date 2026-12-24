package main

// Dark gates. The capability work (ut-docs#8550) and Connect Stripe
// (ADR-0260, epic ut-docs#8198) are proven only against fakes, never against
// real Stripe, so both ship OFF. Each sits behind one bool plugin setting,
// default false, that the settings screen never shows (show_when on
// currency "never", the stripe_reader_id pattern). Turning one on is a
// setting write for that shop, no new release.
//
// Off means exactly the v1.12.0 behaviour: the authorize path ignores the
// capability settings and never reports a tip; the capability hooks answer
// {"ok":false,"error":"not_enabled"} with no Stripe call; the Connect Stripe
// panel answers an empty document (core hides the card) and never calls
// payment_connect or secret_set.

const (
	capsFlagSetting    = "stripe_capabilities_preview"
	connectFlagSetting = "stripe_app_connect"
)

// capsOpts are the terminal charger's capability options.
type capsOpts struct {
	manual, tipOff, customerCancel, reportTip, hold, slip, tillTip bool
	tipEligible                                                    *int64
	receiptEmail                                                   string
}

// capsOptions reads the capability settings, or the legacy zero value while
// the preview is off.
func capsOptions(get func(string) string, p eventPayload) capsOpts {
	if !truthy(get(capsFlagSetting)) {
		return capsOpts{}
	}
	return capsOpts{
		manual:         get("stripe_capture_method") == captureManual,
		tipOff:         get("stripe_tip_mode") == tipModeOff,
		customerCancel: truthy(get("stripe_customer_cancel")),
		reportTip:      true,
		receiptEmail:   p.Email,
		hold:           p.Hold,
		slip:           true,
		tillTip:        p.Tip > 0,
		tipEligible:    p.TipEligible,
	}
}

// capsHooksEnabled: the capability hooks run only with the preview on.
func capsHooksEnabled(get func(string) string) bool { return truthy(get(capsFlagSetting)) }

// capHookDark is a capability hook's answer while the preview is off.
func capHookDark() []byte { return hookFail("not_enabled", nil) }

// connectEnabled: the Connect Stripe panel draws and acts only when on.
func connectEnabled(get func(string) string) bool { return truthy(get(connectFlagSetting)) }

// applyCaps sets the charger's capability options (the zero value while dark).
func applyCaps(c *terminalCharger, o capsOpts) {
	c.manual, c.tipOff, c.customerCancel, c.receiptEmail = o.manual, o.tipOff, o.customerCancel, o.receiptEmail
	c.hold, c.slip, c.tillTip, c.tipEligible = o.hold, o.slip, o.tillTip, o.tipEligible
}

// reportedTip is the tip_amount for an approval: 0 (omitted) while dark.
func reportedTip(out outcome, o capsOpts) int64 {
	if !o.reportTip {
		return 0
	}
	return out.tip
}

// capHookAnswer answers one capability hook. While dark it answers
// not_enabled before anything else: no key read, no Stripe call.
func capHookAnswer(kind string, get func(string) string, api stripeAPI, p eventPayload, currency string) []byte {
	if !capsHooksEnabled(get) {
		return capHookDark()
	}
	if p.Op == "supported" { // "is this switched on?", asked by core before it shows a button
		return hookOK(nil)
	}
	return capHookRun(kind, api, p, get("stripe_tip_percents"), currency)
}
