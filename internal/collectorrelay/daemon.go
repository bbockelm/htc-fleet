package collectorrelay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/cedar/ccb"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/daemon"
)

// Subsys is the relay's subsystem: its name in DAEMON_LIST, and the prefix
// of its settings.
const Subsys = "COLLECTOR_RELAY"

// The relay's own settings. COLLECTOR_HOST names the collectors that it
// forwards to, and with USE_OUTBOUND_CCB, OUTBOUND_CCB_ADDRESS the brokers
// through which it reaches them. Its connections to the collectors are
// encrypted, whatever SEC_CLIENT_ENCRYPTION says.
const (
	// StateFileKnob is where the relay writes its State. Default
	// $(SPOOL)/collector_relay.json.
	StateFileKnob = "HTC_EP_COLLECTOR_RELAY_STATE_FILE"
)

// RunDaemon runs the relay under condor_master until it is told to stop.
// args are those that condor_master passes: -local-name NAME and -sock ID
// count, -f and -t are ignored.
func RunDaemon(args []string) error {
	localName, err := parseArgs(args)
	if err != nil {
		return err
	}
	cfg, err := config.NewWithOptions(config.ConfigOptions{Subsystem: Subsys, LocalName: localName})
	if err != nil {
		return fmt.Errorf("loading the configuration: %w", err)
	}
	d, err := daemon.New(daemon.Options{Subsys: Subsys, LocalName: localName, Config: cfg})
	if err != nil {
		return err
	}
	log := d.Slog()

	upstreams, brokers, err := targets(d.Config())
	if err != nil {
		return err
	}
	stateFile, _ := d.Config().Get(StateFileKnob)
	if stateFile == "" {
		spool, _ := d.Config().Get("SPOOL")
		if spool == "" {
			return fmt.Errorf("neither %s nor SPOOL is set", StateFileKnob)
		}
		stateFile = filepath.Join(spool, "collector_relay.json")
	}

	ln, err := d.Listener(func() (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	})
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	if sock := d.SharedPortName(); sock != "" {
		for _, u := range upstreams {
			if strings.Contains(u, "sock="+sock) && onThisHost(u) {
				return fmt.Errorf("COLLECTOR_HOST names this relay, %s", u)
			}
		}
	}

	sec, err := d.ServerSecurityConfig(commands.UPDATE_STARTD_AD, "ADVERTISE_STARTD")
	if err != nil {
		return fmt.Errorf("building the security policy: %w", err)
	}
	srv := cedarserver.New(sec)
	if err := d.InstallSecurityLevels(srv); err != nil {
		return fmt.Errorf("building the security policy: %w", err)
	}
	az, err := d.NewAuthz(daemon.AuthzOptions{})
	if err != nil {
		return fmt.Errorf("building the authorization policy: %w", err)
	}
	srv.Authorizer = LocalAdvertisers(az.Authorize)
	d.RegisterDefaultCommands(srv)

	// The relay advertises as this host's own daemons: with this host's
	// credentials.
	ctx := htcondor.WithDaemonCredential(context.Background(), "the collector relay forwards this host's ads")
	upstreamSessions := &sessions{lifetime: sessionLifetime}
	dial := DialConfig{
		Security: func(ctx context.Context, command int, address string) (*security.SecurityConfig, error) {
			sec, err := htcondor.GetSecurityConfigOrDefault(ctx, d.Config(), command, "CLIENT", address)
			if err == nil {
				sec.Encryption = security.SecurityRequired
				sec.SessionCache = upstreamSessions.get(time.Now())
			}
			return sec, err
		},
		Brokers: brokers,
		BrokerSecurity: func(ctx context.Context) (*security.SecurityConfig, error) {
			return htcondor.GetSecurityConfigOrDefault(ctx, d.Config(), ccb.CommandProxyConnect, "CLIENT", "")
		},
	}
	relay, err := New(Options{Upstreams: upstreams, Dial: dial.Dial, StateFile: stateFile, Log: log})
	if err != nil {
		return err
	}
	relay.Register(srv)
	log.Info("collector relay starting", "collectors", upstreams, "brokers", brokers, "state_file", stateFile)

	// The relay reads where to forward when it starts: condor_master starts
	// it again when that changes.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	d.OnReconfig(func(cfg *config.Config) {
		u, b, err := targets(cfg)
		if err == nil && slices.Equal(u, upstreams) && slices.Equal(b, brokers) {
			return
		}
		if err == nil {
			err = errors.New("COLLECTOR_HOST or OUTBOUND_CCB_ADDRESS changed")
		}
		log.Info("stopping to start again", "reason", err)
		cancel(err)
	})

	serve := az.Serve(srv, log)
	err = d.Serve(ctx, ln, func(ctx context.Context, ln net.Listener) error {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = relay.Run(ctx)
		}()
		err := serve(ctx, ln)
		<-done
		return err
	})
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// sessionLifetime is how long the relay uses a security session with a
// collector. A collector that refuses a command on a session that it resumes
// does not say so; a new session's handshake does.
const sessionLifetime = 20 * time.Minute

// sessions is a cache of security sessions that is replaced by an empty one
// every lifetime.
type sessions struct {
	lifetime time.Duration

	mu    sync.Mutex
	cache *security.SessionCache
	made  time.Time
}

func (s *sessions) get(now time.Time) *security.SessionCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil || now.Sub(s.made) >= s.lifetime || now.Before(s.made) {
		s.cache, s.made = security.NewSessionCache(), now
	}
	return s.cache
}

// targets reads the collectors that the relay forwards to, and the brokers
// through which it reaches them, if any.
func targets(cfg *config.Config) (upstreams, brokers []string, err error) {
	collectors, _ := cfg.Get("COLLECTOR_HOST")
	if upstreams = SplitAddresses(collectors); len(upstreams) == 0 {
		return nil, nil, errors.New("COLLECTOR_HOST names no collector")
	}
	if cfg.GetBool("USE_OUTBOUND_CCB", false) {
		brokerList, _ := cfg.Get("OUTBOUND_CCB_ADDRESS")
		if brokers = strings.Fields(brokerList); len(brokers) == 0 {
			return nil, nil, errors.New("USE_OUTBOUND_CCB is true, but OUTBOUND_CCB_ADDRESS names no broker")
		}
	}
	return upstreams, brokers, nil
}

// parseArgs returns the -local-name that condor_master passes, if any.
func parseArgs(args []string) (string, error) {
	var localName string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch arg {
		case "-local-name", "-sock", "-p":
			if len(args) == 0 {
				return "", fmt.Errorf("%s needs a value", arg)
			}
			if arg == "-local-name" {
				localName = args[0]
			}
			args = args[1:]
		case "-f", "-t":
		default:
			return "", fmt.Errorf("unknown argument %q", arg)
		}
	}
	return localName, nil
}

// LocalAdvertisers wraps an authorizer so that only a peer on this host may
// advertise: the relay's commands at their ADVERTISE levels.
func LocalAdvertisers(authorize func(perm, peerAddr, user string) bool) func(perm, peerAddr, user string) bool {
	perms := Perms()
	return func(perm, peerAddr, user string) bool {
		if slices.Contains(perms, perm) && !localPeer(peerAddr) {
			return false
		}
		return authorize(perm, peerAddr, user)
	}
}

// localPeer reports whether peerAddr, "host:port", is on this host: a
// loopback address, one of this host's own, or a Unix socket.
func localPeer(peerAddr string) bool {
	host, _, err := net.SplitHostPort(peerAddr)
	if err != nil {
		host = peerAddr
	}
	if host == "" || strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}
