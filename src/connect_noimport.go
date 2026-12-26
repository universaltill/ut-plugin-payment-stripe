//go:build wasip1 && !devinstall

package main

// Tills before 0.43.0 have no payment_connect, and a module that imports a
// function the till lacks does not start: no card payment would work there. The
// panel is not in the release manifest, so the release build leaves the import
// out and answers like a till that has not granted it. Connect Stripe going
// live needs the import back (TestReleaseBuildRunsOnTheOldestTill).
func paymentConnect(_, _, _, _, _, _, _, _ uint32) int32 { return -2 }
