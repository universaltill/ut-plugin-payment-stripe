//go:build devinstall

package main

// devInstallBuild is true only in a build made with `-tags devinstall`
// (scripts/dev-bundle.sh, for the local debug till and its fake Stripe at
// 127.0.0.1). Never built by scripts/build.sh or scripts/package.sh.
const devInstallBuild = true
