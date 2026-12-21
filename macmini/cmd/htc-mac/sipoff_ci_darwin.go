//go:build htc_mac_ci_sip_off

package main

// ciSIPOff lets the guard run on a Mac without System Integrity Protection,
// as GitHub's runners are, so that tests there run jobs. A release refuses a
// program built with it.
const ciSIPOff = true
