//go:build !htc_mac_ci_sip_off

package main

// ciSIPOff is true only in a build for tests on Macs without System Integrity
// Protection.
const ciSIPOff = false
