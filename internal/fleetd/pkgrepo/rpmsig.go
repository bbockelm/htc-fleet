package pkgrepo

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// The parts of an RPM that RPMSigned reads.
const (
	rpmLeadSize = 96
	// Signature header tags that hold an OpenPGP signature of the main
	// header: RPMSIGTAG_DSA and RPMSIGTAG_RSA, one binary signature each,
	// and RPMSIGTAG_OPENPGP, an array of them in base64.
	rpmSigDSA     = 267
	rpmSigRSA     = 268
	rpmSigOpenPGP = 278

	rpmTypeBin         = 7
	rpmTypeStringArray = 8

	// Bounds on what is read of a header.
	rpmMaxEntries = 1 << 16
	rpmMaxData    = 64 << 20
)

var (
	rpmLeadMagic   = []byte{0xed, 0xab, 0xee, 0xdb}
	rpmHeaderMagic = []byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0}
)

type rpmEntry struct{ tag, typ, offset, count uint32 }

// rpmHeader reads a header: its index, its data, and all of its bytes.
func rpmHeader(r io.Reader) (entries []rpmEntry, data, raw []byte, err error) {
	intro := make([]byte, 16)
	if _, err := io.ReadFull(r, intro); err != nil {
		return nil, nil, nil, err
	}
	if !bytes.Equal(intro[:8], rpmHeaderMagic) {
		return nil, nil, nil, errors.New("not an RPM header")
	}
	n, size := binary.BigEndian.Uint32(intro[8:12]), binary.BigEndian.Uint32(intro[12:16])
	if n > rpmMaxEntries || size > rpmMaxData {
		return nil, nil, nil, errors.New("the RPM header is too large")
	}
	rest := make([]byte, 16*int(n)+int(size))
	if _, err := io.ReadFull(r, rest); err != nil {
		return nil, nil, nil, err
	}
	for i := range int(n) {
		b := rest[16*i:]
		entries = append(entries, rpmEntry{binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:]),
			binary.BigEndian.Uint32(b[8:]), binary.BigEndian.Uint32(b[12:])})
	}
	return entries, rest[16*int(n):], append(intro, rest...), nil
}

// rpmSignatures returns the OpenPGP signatures of the main header that a
// signature header holds.
func rpmSignatures(entries []rpmEntry, data []byte) [][]byte {
	var out [][]byte
	for _, e := range entries {
		if int64(e.offset) > int64(len(data)) {
			continue
		}
		at := data[e.offset:]
		switch {
		case (e.tag == rpmSigRSA || e.tag == rpmSigDSA) && e.typ == rpmTypeBin && int64(e.count) <= int64(len(at)):
			out = append(out, at[:e.count])
		case e.tag == rpmSigOpenPGP && e.typ == rpmTypeStringArray:
			for range e.count {
				s, rest, ok := bytes.Cut(at, []byte{0})
				if !ok {
					break
				}
				if sig, err := base64.StdEncoding.DecodeString(string(s)); err == nil {
					out = append(out, sig)
				}
				at = rest
			}
		}
	}
	return out
}

// RPMSigned reports whether the header of the RPM that r reads carries an
// OpenPGP signature that one of keys made and that holds, as rpm checks it
// before installing a package. A package that has none, or only others, is
// not signed by keys; one that cannot be read is an error.
func RPMSigned(r io.Reader, keys openpgp.EntityList, now time.Time) (bool, error) {
	lead := make([]byte, rpmLeadSize)
	if _, err := io.ReadFull(r, lead); err != nil {
		return false, fmt.Errorf("reading the RPM's lead: %w", err)
	}
	if !bytes.Equal(lead[:4], rpmLeadMagic) {
		return false, errors.New("not an RPM")
	}
	entries, data, raw, err := rpmHeader(r)
	if err != nil {
		return false, fmt.Errorf("the RPM's signature header: %w", err)
	}
	// The signature header is padded to a multiple of 8 bytes.
	if pad := (8 - len(raw)%8) % 8; pad > 0 {
		if _, err := io.CopyN(io.Discard, r, int64(pad)); err != nil {
			return false, err
		}
	}
	sigs := rpmSignatures(entries, data)
	if len(sigs) == 0 || len(keys) == 0 {
		return false, nil
	}
	_, _, header, err := rpmHeader(r)
	if err != nil {
		return false, fmt.Errorf("the RPM's header: %w", err)
	}
	cfg := &packet.Config{Time: func() time.Time { return now }}
	for _, sig := range sigs {
		if _, err := openpgp.CheckDetachedSignature(keys, bytes.NewReader(header), bytes.NewReader(sig), cfg); err == nil {
			return true, nil
		}
	}
	return false, nil
}
