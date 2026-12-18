package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// CollectorPort is the port of a collector whose address has none.
const CollectorPort = "9618"

// SplitCollectors splits a list of collectors as HTCondor's COLLECTOR_HOST is
// written: separated by commas or spaces, each a host, host:port or
// <host:port?...>.
func SplitCollectors(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		if t := cur.String(); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	for _, r := range s {
		switch {
		case r == '<':
			depth++
		case r == '>' && depth > 0:
			depth--
		case depth == 0 && (r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'):
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out
}

// CollectorAddress gives a collector's address in one form, to compare
// addresses: the host in lower case without a final dot, and its port, which
// is CollectorPort if none is given. Of <host:port?...> only host and port
// count.
func CollectorAddress(s string) (string, error) {
	text := strings.TrimSpace(s)
	if inner, ok := strings.CutPrefix(text, "<"); ok {
		var closed bool
		if inner, closed = strings.CutSuffix(inner, ">"); !closed {
			return "", fmt.Errorf("%q is not an address", s)
		}
		text, _, _ = strings.Cut(inner, "?")
	}
	host, port, err := net.SplitHostPort(text)
	if err != nil {
		// A host alone, or an IPv6 address without brackets.
		host, port = strings.Trim(text, "[]"), CollectorPort
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	n, err := strconv.ParseUint(port, 10, 16)
	if host == "" || strings.ContainsAny(host, "/?<>@ ") || err != nil || n == 0 {
		return "", fmt.Errorf("%q is not an address", s)
	}
	return net.JoinHostPort(host, strconv.FormatUint(n, 10)), nil
}
