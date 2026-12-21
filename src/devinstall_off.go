//go:build !devinstall

package main

// devInstallBuild is false in every normal build: the install link must be an
// https link on stripe.com (connect.go installLinkOK).
const devInstallBuild = false
