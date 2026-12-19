package acl

import "testing"

func TestACLWritesRefusesWhatItCannotRead(t *testing.T) {
	for _, filesec := range [][]byte{nil, make([]byte, 44), append([]byte{0x6d, 0xc1, 0x2c, 0x01}, make([]byte, 32)...)} {
		if aclWrites("x", filesec) == nil {
			t.Errorf("%x: read", filesec)
		}
	}
	// One entry claimed, none there.
	short := append([]byte{0x6d, 0xc1, 0x2c, 0x01}, make([]byte, 40)...)
	short[36] = 1
	if aclWrites("x", short) == nil {
		t.Error("a missing entry was read")
	}
}
