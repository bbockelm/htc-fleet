package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/htcondor/cedar/addresses"
)

// CollectorPort is the port of a collector whose address has none.
const CollectorPort = "9618"

// Collector is a collector's address, as HTCondor's COLLECTOR_HOST gives it:
// host, host:port, host:port?sock=name or <host:port?sock=name&...>.
type Collector struct {
	Host string // in lower case, without a final dot or brackets
	Port string
	Sock string // the name of the collector behind a shared port, if any
}

// String is the address in one form, so that equal addresses are equal
// strings, and HTCondor reads it as the same collector.
func (c Collector) String() string {
	hp := net.JoinHostPort(c.Host, c.Port)
	if c.Sock == "" {
		return hp
	}
	return "<" + hp + "?sock=" + c.Sock + ">"
}

// SplitCollectors splits a list of collectors as HTCondor's COLLECTOR_HOST is
// written: separated by commas or spaces, each a host, host:port,
// host:port?sock=name or <host:port?...>.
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

// ParseCollector reads one collector's address. A host without a port has
// CollectorPort. Of the parameters after '?', only sock names the collector.
func ParseCollector(s string) (Collector, error) {
	bad := fmt.Errorf("%q is not a collector's address", s)
	text := strings.TrimSpace(s)
	if inner, ok := strings.CutPrefix(text, "<"); ok {
		var closed bool
		if text, closed = strings.CutSuffix(inner, ">"); !closed {
			return Collector{}, bad
		}
	}
	primary, query, _ := strings.Cut(text, "?")
	var c Collector
	if query != "" {
		info, err := addresses.ParseSinful("<x:1?" + query + ">")
		if err != nil {
			return Collector{}, bad
		}
		c.Sock = info.SharedPortID
		if _, given := info.Params["sock"]; given && !addresses.IsValidSharedPortID(c.Sock) {
			return Collector{}, bad
		}
	}
	host, port, err := net.SplitHostPort(primary)
	if err != nil {
		// A host alone, or an IPv6 address without brackets.
		host, port = strings.Trim(primary, "[]"), CollectorPort
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	n, err := strconv.ParseUint(port, 10, 16)
	if host == "" || strings.ContainsAny(host, "/?<>@ ,[]$()") || err != nil || n == 0 {
		return Collector{}, bad
	}
	c.Host, c.Port = host, strconv.FormatUint(n, 10)
	return c, nil
}

// ParseCollectors reads a list of collectors. It returns those that it can
// read, and an error about the first that it cannot.
func ParseCollectors(s string) ([]Collector, error) {
	var out []Collector
	var first error
	for _, e := range SplitCollectors(s) {
		c, err := ParseCollector(e)
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		out = append(out, c)
	}
	return out, first
}
