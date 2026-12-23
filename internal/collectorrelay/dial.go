package collectorrelay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/htcondor/cedar/addresses"
	"github.com/htcondor/cedar/ccb"
	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/security"
	"github.com/htcondor/cedar/stream"
)

// DefaultPort is a collector's port when its address names none.
const DefaultPort = "9618"

// DialConfig says how to reach the collectors.
type DialConfig struct {
	// Security returns the policy and credentials for command to the
	// collector at address. Required.
	Security func(ctx context.Context, command int, address string) (*security.SecurityConfig, error)
	// Brokers, if any, are the brokers of OUTBOUND_CCB_ADDRESS: each is
	// asked in turn to reach the collector, which is then authenticated end
	// to end through it. A collector on this host is reached directly.
	Brokers []string
	// BrokerSecurity returns the policy and credentials towards a broker.
	// Required with Brokers.
	BrokerSecurity func(ctx context.Context) (*security.SecurityConfig, error)
	// Direct reports whether the collector at address is reached without a
	// broker. Default: if address is a loopback address, which no broker may
	// be asked to reach.
	Direct func(address string) bool
	// Timeout bounds reaching a collector. Default 30s.
	Timeout time.Duration
}

// Dial reaches the collector at address and authenticates for command.
func (dc DialConfig) Dial(ctx context.Context, address string, command int) (*stream.Stream, error) {
	name := commandName(command)
	var err error
	for range 2 {
		var st *stream.Stream
		st, err = dc.connect(ctx, address)
		if err != nil {
			return nil, err
		}
		var sec *security.SecurityConfig
		sec, err = dc.Security(ctx, command, address)
		if err != nil {
			_ = st.Close()
			return nil, err
		}
		sec.Command = command
		_, err = security.NewAuthenticator(sec, st).ClientHandshake(ctx)
		if err == nil {
			return st, nil
		}
		_ = st.Close()
		// A session that the collector forgot: once more, without it.
		if !security.IsSessionResumptionError(err) {
			break
		}
	}
	return nil, fmt.Errorf("%s did not accept %s: %w", address, name, err)
}

// connect opens a connection to address, directly or through a broker.
func (dc DialConfig) connect(ctx context.Context, address string) (*stream.Stream, error) {
	timeout := cmpOr(dc.Timeout, 30*time.Second)
	direct := dc.Direct
	if direct == nil {
		direct = onThisHost
	}
	if len(dc.Brokers) == 0 || direct(address) {
		cl := client.NewClient(&client.ClientConfig{Address: address, Timeout: timeout, ClientName: "collector relay"})
		if err := cl.Connect(ctx); err != nil {
			// Without the address again, as the error names it twice.
			var opErr *net.OpError
			if errors.As(err, &opErr) && opErr.Err != nil {
				err = opErr.Err
			}
			return nil, fmt.Errorf("cannot reach %s: %w", address, err)
		}
		return cl.GetStream(), nil
	}
	sec, err := dc.BrokerSecurity(ctx)
	if err != nil {
		return nil, err
	}
	target, err := resolved(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %w", address, err)
	}
	var errs []error
	for _, broker := range dc.Brokers {
		conn, err := ccb.OutboundConnect(ctx, broker, target, ccb.OutboundOptions{
			Security: sec, Name: "collector relay", Timeout: timeout,
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		st := stream.NewStream(conn)
		st.SetPeerAddr(address)
		return st, nil
	}
	return nil, fmt.Errorf("cannot reach %s through %s: %w", address, strings.Join(dc.Brokers, ", "), errors.Join(errs...))
}

// SplitAddresses splits a COLLECTOR_HOST list, by commas or spaces, into
// addresses with a port each.
func SplitAddresses(list string) []string {
	var out []string
	for _, a := range strings.FieldsFunc(list, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		out = append(out, withPort(a))
	}
	return out
}

// withPort is address with DefaultPort if it names no port.
func withPort(address string) string {
	if strings.HasPrefix(address, "<") {
		return address
	}
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}
	return net.JoinHostPort(strings.Trim(address, "[]"), DefaultPort)
}

// Sinful is address as a sinful string, which a broker takes.
func Sinful(address string) string {
	if strings.HasPrefix(address, "<") {
		return address
	}
	return "<" + withPort(address) + ">"
}

// resolved is address as a sinful with an IP address, IPv4 if it has one, as
// HTCondor's daemons name the target to a broker.
func resolved(ctx context.Context, address string) (string, error) {
	sinful := Sinful(address)
	info, err := addresses.ParseSinful(sinful)
	if err != nil {
		return "", err
	}
	if net.ParseIP(strings.Trim(info.Host, "[]")) != nil {
		return sinful, nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", info.Host)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("%s has no address", info.Host)
	}
	ip := ips[0]
	for _, a := range ips {
		if a.Unmap().Is4() {
			ip = a.Unmap()
			break
		}
	}
	host := ip.String()
	if ip.Is6() {
		host = "[" + host + "]"
	}
	return strings.Replace(sinful, info.Host+":", host+":", 1), nil
}

// onThisHost reports whether address is a loopback address, which no broker
// may be asked to reach.
func onThisHost(address string) bool {
	info, err := addresses.ParseSinful(Sinful(address))
	if err != nil {
		return false
	}
	if strings.EqualFold(info.Host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(info.Host, "[]"))
	return ip != nil && ip.IsLoopback()
}
