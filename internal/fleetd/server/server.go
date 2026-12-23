// Package server is the fleet service: the API that hosts use, the web
// interface and its API, and the loop that follows the configuration
// repository.
package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/logstore"
	"github.com/htcondor/htc-fleet/internal/fleetd/mint"
	"github.com/htcondor/htc-fleet/internal/fleetd/notify"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/webui"
	"github.com/htcondor/htc-fleet/keys"
	"golang.org/x/time/rate"
)

// Options are what the server needs besides its configuration.
type Options struct {
	Logger *slog.Logger
	// Installer renders the script that installs the agent. If it is nil the
	// service offers no installation.
	Installer func(InstallerParams) ([]byte, error)
	// PollInterval is how often the repository is checked, if not every
	// minute. The demo checks more often.
	PollInterval time.Duration

	// enrollment replaces the fixed limits of enrollment in tests.
	enrollment *enrollmentLimits
	// advertise replaces the sending of ads to the collectors, and
	// queryPool the pool check's queries, in tests.
	advertise sendAds
	queryPool queryPool
	// tools replace the programs that write the repository's indexes,
	// releasePackageKeys the keys that sign RPMs of releases, and
	// repoKeyBits the size of a new repository key, in tests.
	tools              *repoTools
	releasePackageKeys []keys.PackageKey
	repoKeyBits        int
	// mac and windows replace the Mac package, and the MSI and the setup
	// program, that the program was built with, in tests.
	mac     *builds.MacPackage
	windows *builds.WindowsPackage
	// pages replace the web interface that the program was built with, in
	// tests.
	pages fs.FS
	// appFetch replaces the client that fetches apps' metadata, in tests.
	appFetch *http.Client
	// notifyTransport carries the posts to Slack in tests.
	notifyTransport http.RoundTripper
}

// These are fixed.
const (
	repoPollInterval   = time.Minute
	deviceCodeLifetime = 15 * time.Minute // how long a code that a host shows is good
	journalFileMB      = 10
	journalFiles       = 20 // full ones that are kept
)

// enrollmentLimits bound requests from hosts that nobody has authorized yet.
type enrollmentLimits struct {
	perMinute    int // new requests from one network
	maxPerSource int // open requests from one network
	maxTotal     int // open requests in all
}

var defaultEnrollLimits = enrollmentLimits{perMinute: 20, maxPerSource: 50, maxTotal: 2000}

// InstallerParams is what the install script is made from.
type InstallerParams struct {
	ServiceURL  string                    // without a trailing slash
	ReleaseKeys []string                  // as release.FormatPublicKey writes them
	Builds      map[string]InstallerBuild // by Go architecture name
}

// InstallerBuild is where one build is, and its digest in hex.
type InstallerBuild struct{ URL, SHA256 string }

// Server is the fleet service.
type Server struct {
	cfg        *config.Config
	log        *slog.Logger
	store      *store.Store
	journal    *journaler
	logs       *logstore.Store
	reader     *auditReader // nil if the journal is not served
	advertiser *advertiser  // nil if machines are not advertised
	poolCheck  *poolChecker // nil if the machines' pools are not asked
	repo       *fleetrepo.Repo
	minter     *mint.Minter // nil if the service issues no pool tokens
	oauth      *authServer
	apps       appRequests  // waiting for a person's answer
	appFetch   *http.Client // if not nil, fetches apps' metadata
	mcp        http.Handler // nil if apps may not read
	oidc       *oidcProvider
	hub        *hub
	builds     *builds.Set
	mac        *builds.MacPackage     // nil if the release has none
	windows    *builds.WindowsPackage // nil if the release has none
	installer  func(InstallerParams) ([]byte, error)
	pages      http.Handler
	handler    http.Handler
	https      bool
	poll       time.Duration // between checks of the repository
	enroll     enrollmentLimits
	sendAds    sendAds          // if not nil, replaces the advertiser's sending
	queryPool  queryPool        // if not nil, replaces the pool check's queries
	notify     *notify.Notifier // nil if staff are not told

	pkgRepo            atomic.Pointer[repository] // nil if there is none
	repoWaiting        *repoBuilder               // if another process holds the repository
	tools              *repoTools
	releasePackageKeys []keys.PackageKey
	repoKeyBits        int

	snap atomic.Pointer[fleetrepo.Snapshot]
	told sync.Map // the generation last saved for each host

	// changing is held while a change is checked against the configuration
	// and made, so that neither moves under the other.
	changing sync.Mutex

	syncing     sync.Mutex // one check of the repository at a time
	refusedHere bool       // BadCommit was refused by this process; under syncing
	syncMu      sync.Mutex
	syncInfo    syncState
	prompt      chan struct{}
	previewing  sync.Mutex

	update   atomic.Pointer[updateState]
	updating sync.Mutex // held while the update is read or offered
	// packagesProblem is the last problem with the packages that was
	// logged, and installerProblems those with the Mac package, the MSI and
	// the setup program, by kind.
	packagesMu        sync.Mutex
	packagesProblem   string
	installerProblems map[string]string
	promptUpdate      chan struct{}

	stopping chan struct{} // closed when shutdown starts, to end the long polls

	// By network. A host that is kept out by the second or third has
	// knownLimit instead.
	enrollLimit, registerLimit, networkLimit, failLimit *limiter
	webhookLimit, loginLimit, codeLimit, downloadLimit  *limiter
	distressLimit, publicLimit                          *limiter
	knownLimit                                          *limiter // by host and network
	testLimit, mcpLimit                                 *limiter // by person
	probe                                               *prober
	// By host.
	clientLimit, desiredLimit, statusLimit, poolLimit *limiter
	// eventLogLimit bounds the lines that a host's reports bring to the log,
	// and eventsUnlogged counts those left out.
	eventLogLimit  *limiter
	eventsUnlogged counts

	intakes                 chan struct{} // holds one for each batch being taken
	trailIntake, logsIntake *intake
	activityIntake          *intake
	reading                 chan struct{} // holds one for each reader of logs
	exporting               chan struct{} // holds one for each export of the audit log

	public publicAnswers // of the public leaderboard

	refusalLimit, allRefusals *limiter // of entries in the audit log
	revokedLimit              *limiter
	omitted                   atomic.Int64

	readTimeout, writeTimeout time.Duration

	// beforeWait is called by a long poll that found nothing new, before it
	// waits. Tests use it.
	beforeWait func()
}

// New opens the database and prepares the service.
func New(ctx context.Context, cfg *config.Config, opts Options) (*Server, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	for _, w := range cfg.Warnings() {
		opts.Logger.Warn("configuration: " + w)
	}
	enroll := defaultEnrollLimits
	if opts.enrollment != nil {
		enroll = *opts.enrollment
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	s := &Server{
		cfg: cfg, log: opts.Logger, installer: opts.Installer, mac: cmp.Or(opts.mac, builds.Mac()), windows: cmp.Or(opts.windows, builds.Windows()),
		repo: &fleetrepo.Repo{Config: cfg.Git, TempDir: filepath.Join(cfg.DataDir, "tmp"),
			TokenSetting: cfg.Setting("git.token_file")},
		oidc: &oidcProvider{cfg: cfg.OIDC, secretSetting: cfg.Setting("oidc.client_secret_file"),
			client: &http.Client{Timeout: 30 * time.Second}},
		hub:       newHub(),
		https:     strings.HasPrefix(cfg.PublicURL, "https://"),
		poll:      cmp.Or(opts.PollInterval, repoPollInterval),
		enroll:    enroll,
		sendAds:   opts.advertise,
		queryPool: opts.queryPool,

		tools: opts.tools, releasePackageKeys: opts.releasePackageKeys, repoKeyBits: opts.repoKeyBits,
		prompt:   make(chan struct{}, 1),
		stopping: make(chan struct{}),

		readTimeout:  30 * time.Second,
		writeTimeout: 2 * time.Minute, // a download of the agent

		promptUpdate: make(chan struct{}, 1),

		enrollLimit:   newLimiter(enroll.perMinute, enroll.perMinute),
		registerLimit: newLimiter(enroll.perMinute, enroll.perMinute),
		networkLimit:  newLimiter(1200, 1200),
		failLimit:     newLimiter(60, 60),
		webhookLimit:  newLimiter(60, 60),
		knownLimit:    newLimiter(30, 30),
		clientLimit:   newLimiter(30, 30),
		loginLimit:    newLimiter(60, 60),
		codeLimit:     newLimiter(30, 30),
		desiredLimit:  newLimiter(120, 120),
		statusLimit:   newLimiter(30, 30),
		eventLogLimit: newLimiter(6, 20),
		poolLimit:     newLimiter(1, 10),
		downloadLimit: newLimiter(300, 300),
		distressLimit: newLimiter(30, 30),
		publicLimit:   newLimiter(publicPerMinute, publicPerMinute),
		testLimit:     newLimiter(testsPerMinute, testsBurst),
		mcpLimit:      newLimiter(mcpPerMinute, mcpPerMinute),
		appFetch:      opts.appFetch,
		probe:         newProber(),

		intakes:      make(chan struct{}, maxIntakes),
		reading:      make(chan struct{}, maxReaders),
		exporting:    make(chan struct{}, maxExports),
		refusalLimit: newLimiter(refusalsPerMinute, refusalsBurst),
		allRefusals:  newLimiter(allRefusalsPerMinute, allRefusalsBurst),
		revokedLimit: newLimiter(1, 1),
	}
	s.revokedLimit.limit = rate.Every(revokedEvery)
	s.trailIntake = newIntake(s.intakes, trailPerMinute, trailBurst)
	s.logsIntake = newIntake(s.intakes, logsPerMinute, logsBurst)
	s.activityIntake = newIntake(s.intakes, activityPerMinute, activityBurst)
	if cfg.PoolTokens.Enabled {
		s.minter = cfg.Minter()
	}
	s.notify = s.newNotifier(opts.notifyTransport)
	// Left by a fetch that was cut short.
	if err := os.RemoveAll(s.repo.TempDir); err != nil {
		return nil, err
	}
	var err error
	if s.builds, err = builds.New(cfg.ZygoteDir); err != nil {
		return nil, err
	}
	if _, _, why := s.distribution(); why != "" {
		s.log.Info("machines are not offered an installation", "reason", why)
	}
	// Hashed now, so that the first person to ask does not wait.
	if pkgs := s.packages(); len(pkgs) > 0 {
		names := make([]string, 0, len(pkgs))
		for _, p := range pkgs {
			names = append(names, p.Name)
		}
		s.log.Info("machines are offered packages of htc-zygote", "packages", names)
	}
	if mac, signed := s.macPackage(); mac != nil {
		s.log.Info("Macs are offered a package", "package", mac.Name, "signed", signed)
	} else if s.mac != nil {
		s.log.Info("Macs are not offered a package: it is not beside the builds", "package", s.mac.Name)
	}
	if s.windows != nil {
		if _, _, why := s.windowsScript(); why != "" {
			s.log.Info("Windows PCs are not offered an installation", "reason", why)
		} else {
			s.log.Info("Windows PCs are offered an installation", "package", s.windows.Name, "signed", s.windows.Signed)
		}
		if setup := s.windowsSetup(); setup != nil {
			s.log.Info("Windows PCs are offered the setup program", "package", setup.Name)
		}
	}
	files, err := webui.Export()
	if opts.pages != nil {
		files = opts.pages
	}
	if err == nil {
		s.pages, err = webui.New(files)
	}
	if err != nil {
		return nil, err
	}
	if cfg.MCP.Enabled {
		s.mcp = s.mcpHandler()
	}
	mux, err := s.mux()
	if err != nil {
		return nil, err
	}
	s.handler = s.logged(withHeaders(s.https, mux))
	if s.store, err = store.Open(filepath.Join(cfg.DataDir, store.FileName), nil); err != nil {
		return nil, err
	}
	if err := s.store.SetAppointmentLimit(ctx, cfg.Enrollment.MaxAppointment.D()); err != nil {
		return nil, errors.Join(err, s.store.Close())
	}
	if err := s.open(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

// open reads what is stored, and opens the files beside the database.
func (s *Server) open(ctx context.Context) error {
	if err := s.useKeys(ctx); err != nil {
		return err
	}
	key, err := s.oauthKey(ctx)
	if err != nil {
		return err
	}
	if s.oauth, err = newAuthServer(s, key); err != nil {
		return err
	}
	if err := s.openRepository(ctx); err != nil {
		return err
	}
	lim := s.cfg.Logs
	if s.logs, err = logstore.Open(filepath.Join(s.cfg.DataDir, "logs"), logstore.Limits{PerHost: int64(lim.PerMachineMB) << 20,
		Total: int64(lim.TotalMB) << 20, Keep: lim.Keep.D()}, nil); err != nil {
		return err
	}
	if s.journal, err = openJournal(ctx, s.cfg, s.store, s.log, s.notify); err != nil {
		return err
	}
	if s.cfg.Audit.ReadAddress != "" {
		cc, err := s.cfg.HTCondor()
		if err != nil {
			return err
		}
		if s.reader, err = newAuditReader(cc, s.journal.journal); err != nil {
			return err
		}
	}
	if len(s.cfg.Advertise.Collectors) > 0 {
		if s.advertiser, err = newAdvertiser(s, s.cfg); err != nil {
			return err
		}
		s.hub.onChange = s.advertiseSoon
	}
	if s.cfg.PoolCheck.Enabled {
		if s.poolCheck, err = newPoolChecker(s, s.cfg); err != nil {
			return err
		}
	}
	if err := s.loadConfiguration(ctx); err != nil {
		return err
	}
	_, err = s.readUpdate(ctx)
	return err
}

// Handler serves everything.
func (s *Server) Handler() http.Handler { return s.handler }

// Close completes the journal and closes the database. Run does this itself.
func (s *Server) Close() error {
	var err error
	if s.journal != nil {
		err = s.journal.close()
	}
	return errors.Join(err, s.closeRepository(), s.store.Close())
}

// shutdownTime is how long requests in progress have to finish.
const shutdownTime = 15 * time.Second

// Run serves on ln and follows the repository until ctx ends. Then it answers
// the requests that wait, finishes the others, and closes the database.
func (s *Server) Run(ctx context.Context, ln net.Listener) error {
	if s.cfg.TLSCertFile != "" {
		certs, err := newCertReloader(s.cfg.TLSCertFile, s.cfg.TLSKeyFile, s.log)
		if err != nil {
			return errors.Join(err, s.Close())
		}
		ln = tls.NewListener(ln, &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.get,
			NextProtos: []string{"h2", "http/1.1"}})
	}
	var readers net.Listener
	if s.reader != nil {
		var err error
		if readers, err = (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Audit.ReadAddress); err != nil {
			return errors.Join(fmt.Errorf("%s: %w", s.cfg.Setting("audit.read_address"), err), s.Close())
		}
	}
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       s.readTimeout,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	background, stop := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	wg.Go(func() { s.follow(background) })
	wg.Go(func() { s.followUpdates(background) })
	wg.Go(func() { s.waitForRepository(background) })
	wg.Go(func() { s.prune(background) })
	wg.Go(func() { s.journal.follow(background) })
	if readers != nil {
		s.log.Info("serving the audit journal", "address", readers.Addr().String())
		wg.Go(func() { s.reader.serve(background, readers) })
	}
	if s.notify != nil {
		s.log.Info("telling staff through Slack")
		wg.Go(func() { s.notify.Run(background) })
	}
	if s.advertiser != nil {
		s.log.Info("advertising machines", "collectors", strings.Join(s.cfg.Advertise.Collectors, ", "),
			"interval", s.advertiser.interval.String())
		wg.Go(func() { s.advertiser.run(background) })
	}
	if s.poolCheck != nil {
		s.log.Info("checking that machines are in their pools", "interval", s.poolCheck.interval.String())
		wg.Go(func() { s.poolCheck.run(background) })
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	s.log.Info("serving", "address", ln.Addr().String(), "public_url", s.cfg.PublicURL)
	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
		s.log.Info("stopping")
		close(s.stopping)
		sctx, cancel := context.WithTimeout(background, shutdownTime)
		err = srv.Shutdown(sctx)
		cancel()
	}
	stop()
	wg.Wait()
	return errors.Join(err, s.Close())
}

func (s *Server) prune(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		if err := s.pruneOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("removing what has expired", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) pruneOnce(ctx context.Context) error {
	o, a := s.cfg.OIDC, s.cfg.Audit
	return errors.Join(
		s.noteOmitted(ctx),
		s.store.Prune(ctx, store.Lifetimes{SessionIdle: o.SessionIdle.D(), Session: o.SessionLifetime.D(),
			Approval: s.cfg.Enrollment.ApprovalLifetime.D(), RoutineAudit: a.KeepRoutine.D(), Trail: a.KeepMachines.D(),
			People: a.KeepPeople.D(), Login: loginLife, Activity: s.activityLimits().Keep, AppIdle: s.cfg.MCP.AppIdle.D()}),
		s.logs.Prune())
}

// recorder notes the status of a response.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// logged writes a line for each request. Queries are left out: they hold
// machines' codes and the state of sign-ins.
func (s *Server) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		level := slog.LevelDebug
		if rec.status >= 500 {
			level = slog.LevelWarn
		} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
			level = slog.LevelInfo
		}
		s.log.Log(r.Context(), level, "request", "method", r.Method, "route", r.Pattern, "status", rec.status,
			"ms", time.Since(start).Milliseconds(), "client", s.clientIP(r))
	})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request, _ *request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err := s.store.Ping(r.Context()); err != nil {
		s.log.Error("the database does not answer", "err", err)
		http.Error(w, "the database does not answer", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

func readSecretFile(path string) (string, error) { return config.ReadSecret(path) }

// bodySigned checks a GitHub webhook signature.
func bodySigned(body io.Reader, key, header string) bool {
	want, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	if err != nil || !strings.HasPrefix(header, "sha256=") {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	if _, err := io.Copy(mac, body); err != nil {
		return false
	}
	return hmac.Equal(want, mac.Sum(nil))
}

// repositoryName is the repository as shown to staff.
func (s *Server) repositoryName() string {
	if u, err := url.Parse(s.cfg.Git.Repository); err == nil && u.User != nil {
		return u.Redacted()
	}
	return s.cfg.Git.Repository
}

// certReloader serves the current TLS key pair. It reads the files again at
// most once a minute, and keeps the pair in use if the new one does not load,
// as when only one of the two files has been replaced yet.
type certReloader struct {
	certFile, keyFile string
	log               *slog.Logger

	mu      sync.Mutex
	cert    *tls.Certificate
	certPEM []byte
	checked time.Time
}

func newCertReloader(certFile, keyFile string, log *slog.Logger) (*certReloader, error) {
	c := &certReloader{certFile: certFile, keyFile: keyFile, log: log}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *certReloader) load() error {
	c.checked = time.Now()
	certPEM, err := os.ReadFile(c.certFile)
	if err != nil {
		return err
	}
	if c.cert != nil && bytes.Equal(certPEM, c.certPEM) {
		return nil
	}
	keyPEM, err := os.ReadFile(c.keyFile)
	if err != nil {
		return err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("%s and %s: %w", c.certFile, c.keyFile, err)
	}
	c.cert, c.certPEM = &cert, certPEM
	return nil
}

func (c *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.checked) > time.Minute {
		if err := c.load(); err != nil {
			c.log.Warn("the TLS certificate could not be read again; using the one before", "err", err)
		}
	}
	return c.cert, nil
}
