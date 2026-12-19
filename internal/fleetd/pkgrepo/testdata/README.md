Test packages: `unsigned.rpm` and `test.deb` from nfpm; `signed.rpm` is
`unsigned.rpm` after `rpmsign --addsign` (rpm 6.1) with the signing subkey of
`test-key.asc`, and `other.rpm` after the same with a key that is not in it.

`dpkg-order.txt` lists versions in the order that `dpkg --compare-versions`
(Debian trixie) gives them, oldest first; versions on one line are equal.
